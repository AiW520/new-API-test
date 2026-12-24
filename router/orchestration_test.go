package router

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOrchestrationGatewayAccountingAndRetry(t *testing.T) {
	const publicModel = "orchestration-gateway"
	const primaryModel = "orchestration-text"
	const imageModel = "orchestration-image"
	const fallbackImageModel = "orchestration-image-backup"
	const validCall = `{"id":"image_1","type":"function","function":{"name":"newapi_generate_image","arguments":"{\"prompt\":\"a bird\",\"n\":1}"}}`
	const clientCall = `{"id":"client_1","type":"function","function":{"name":"client_tool","arguments":"{\"value\":\"kept\"}"}}`
	for _, tc := range []struct {
		name                                            string
		autoToken                                       bool
		useRedis                                        bool
		subscriptionQuota                               int64
		autoGroups                                      string
		disablePrimaryAfterImage                        bool
		disableImageAfterPrimary, skipChannelRefresh    bool
		inheritUserGroup                                bool
		revokeAuto                                      string
		playground, revokeSession                       bool
		calls                                           string
		imageError, finalError, retryInitial, plain     bool
		imageFallback, revokeImageFallback              bool
		clientAfterImage                                bool
		disableAfterImage, updateAfterImage             bool
		revokeIdentity                                  string
		revokeAt                                        int
		stream, includeUsage                            bool
		insufficientToken, insufficientWallet           bool
		limitTokenToPublicModel, limitTokenToOtherModel bool
		responseFormat                                  string
		extra                                           string
		imageOverride                                   string
		maxRounds, maxCalls, maxImages                  int
		wantStatus, wantRequests, wantQuota, wantLogs   int
	}{
		{name: "round limit prevents another paid tool", calls: validCall, maxRounds: 1, wantStatus: 429, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "call limit rejects entire tool batch", calls: validCall + `,` + strings.Replace(validCall, `"image_1"`, `"image_2"`, 1), maxCalls: 1, wantStatus: 429, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "image limit prevents paid generation", calls: strings.Replace(validCall, `\"n\":1`, `\"n\":2`, 1), maxImages: 1, wantStatus: 429, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "channel override cannot exceed configured limit", calls: validCall, maxImages: 1, imageOverride: `{"n":2}`, wantStatus: 429, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "auto inherits global groups", autoToken: true, calls: validCall, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "auto configured groups are narrowed", autoToken: true, autoGroups: `["default","vip"]`, calls: validCall, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "disabled primary blocks paid continuation", disablePrimaryAfterImage: true, calls: validCall, wantStatus: 403, wantRequests: 2, wantQuota: 1500, wantLogs: 2},
		{name: "auto selection permission revocation stops further calls", autoToken: true, revokeAuto: "permission", calls: validCall, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "auto token group revocation stops further calls", autoToken: true, autoGroups: `["default","vip"]`, revokeAuto: "token", calls: validCall, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "auto inherited group revocation stops further calls", autoToken: true, revokeAuto: "global", calls: validCall, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "auto binding group revocation stops further calls", autoToken: true, revokeAuto: "binding", calls: validCall, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "primary DB revocation blocks paid continuation with stale cache", disablePrimaryAfterImage: true, skipChannelRefresh: true, calls: validCall, wantStatus: 403, wantRequests: 2, wantQuota: 1500, wantLogs: 2},
		{name: "image DB revocation blocks paid call with stale cache", disableImageAfterPrimary: true, skipChannelRefresh: true, calls: validCall, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "token inheriting user group can delegate images", inheritUserGroup: true, calls: validCall, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "Redis accounting reconciles all paid steps", useRedis: true, calls: validCall, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "Redis cached token cannot retain revoked access", useRedis: true, calls: validCall, revokeIdentity: "token", revokeAt: 2, wantStatus: 403, wantRequests: 2, wantQuota: 1500, wantLogs: 2},
		{name: "Redis request observes image DB revocation", useRedis: true, disableImageAfterPrimary: true, skipChannelRefresh: true, calls: validCall, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "subscription pays all workflow steps without wallet debits", subscriptionQuota: 5000, calls: validCall, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "subscription refunds failed image without refunding planning", subscriptionQuota: 5000, calls: validCall, imageError: true, wantStatus: 503, wantRequests: 2, wantQuota: 500, wantLogs: 1},
		{name: "subscription exhaustion blocks further paid steps", subscriptionQuota: 750, calls: validCall, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "subscription fallback has independent billing records", subscriptionQuota: 5000, calls: validCall, imageFallback: true, wantStatus: 200, wantRequests: 4, wantQuota: 3000, wantLogs: 3},
		{name: "JSON object preserved after image generation", calls: validCall, responseFormat: `{"type":"json_object"}`, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "JSON schema preserved after image generation", calls: validCall, responseFormat: `{"type":"json_schema","json_schema":{"name":"result","strict":true,"schema":{"type":"object","properties":{"status":{"type":"string"}},"required":["status"],"additionalProperties":false}}}`, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "SSE JSON object preserved after image generation", calls: validCall, responseFormat: `{"type":"json_object"}`, stream: true, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "SSE JSON schema preserved after image generation", calls: validCall, responseFormat: `{"type":"json_schema","json_schema":{"name":"result","strict":true,"schema":{"type":"object","properties":{"status":{"type":"string"}},"required":["status"],"additionalProperties":false}}}`, stream: true, includeUsage: true, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "successful loop", calls: validCall, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "playground delegates through a live dashboard session", playground: true, calls: validCall, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "revoked playground session blocks further paid calls", playground: true, revokeSession: true, calls: validCall, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "disabled binding prevents another paid primary round", calls: validCall, disableAfterImage: true, wantStatus: 403, wantRequests: 2, wantQuota: 1500, wantLogs: 2},
		{name: "description updates preserve the running configuration snapshot", calls: validCall, updateAfterImage: true, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "user ban blocks the image delegation", calls: validCall, revokeIdentity: "user", revokeAt: 1, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "token disable blocks the next primary round", calls: validCall, revokeIdentity: "token", revokeAt: 2, wantStatus: 403, wantRequests: 2, wantQuota: 1500, wantLogs: 2},
		{name: "expired token blocks the image delegation", calls: validCall, revokeIdentity: "expiry", revokeAt: 1, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "revoked model access blocks the image delegation", calls: validCall, revokeIdentity: "model", revokeAt: 1, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "changed user group blocks the image delegation", calls: validCall, revokeIdentity: "group", revokeAt: 1, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "changed IP restrictions block the image delegation", calls: validCall, revokeIdentity: "ip", revokeAt: 1, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "buffered SSE final answer", calls: validCall, stream: true, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "SSE usage emitted once on request", calls: validCall, stream: true, includeUsage: true, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "SSE image failure remains an HTTP error", calls: validCall, stream: true, imageError: true, wantStatus: 503, wantRequests: 2, wantQuota: 500, wantLogs: 1},
		{name: "image failure preserves primary charge", calls: validCall, imageError: true, wantStatus: 503, wantRequests: 2, wantQuota: 500, wantLogs: 1},
		{name: "image 503 switches models and charges only the successful fallback", calls: validCall, imageFallback: true, wantStatus: 200, wantRequests: 4, wantQuota: 3000, wantLogs: 3},
		{name: "revoked image fallback is denied before another paid call", calls: validCall, imageFallback: true, revokeImageFallback: true, wantStatus: 403, wantRequests: 2, wantQuota: 500, wantLogs: 1},
		{name: "later primary failure preserves earlier charges", calls: validCall, finalError: true, wantStatus: 503, wantRequests: 3, wantQuota: 1500, wantLogs: 2},
		{name: "initial primary retry retains injected tool", calls: validCall, retryInitial: true, wantStatus: 200, wantRequests: 4, wantQuota: 2000, wantLogs: 3},
		{name: "entire batch validated before paid tools", calls: validCall + `,{"id":"image_2","type":"function","function":{"name":"newapi_generate_image","arguments":"{\"prompt\":\"x\",\"model\":\"unauthorized\"}"}}`, wantStatus: 502, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "duplicate ids cannot cause partial execution", calls: validCall + `,` + validCall, wantStatus: 502, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "tool type checked before execution", calls: strings.Replace(validCall, `"type":"function"`, `"type":"custom"`, 1), wantStatus: 502, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "override cannot exceed image budget", calls: validCall, imageOverride: `{"n":9}`, wantStatus: 429, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "ordinary model preserved", plain: true, wantStatus: 200, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "insufficient token quota prevents image call", calls: validCall, insufficientToken: true, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "insufficient wallet prevents image call", calls: validCall, insufficientWallet: true, wantStatus: 403, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "token may delegate explicitly bound child models", calls: validCall, limitTokenToPublicModel: true, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "token still must allow the public orchestration model", calls: validCall, limitTokenToOtherModel: true, wantStatus: 403},
		{name: "explicit auto tool choice orchestrates", calls: validCall, extra: `,"tool_choice":"auto"`, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "client-only tool calls are returned to the client", calls: clientCall, extra: `,"tools":[{"type":"function","function":{"name":"client_tool","parameters":{"type":"object"}}}]`, wantStatus: 200, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "client tool calls retain SSE indexes", calls: clientCall, stream: true, includeUsage: true, extra: `,"tools":[{"type":"function","function":{"name":"client_tool","parameters":{"type":"object"}}}]`, wantStatus: 200, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "mixed client and internal calls preserve both results", calls: validCall + `,` + clientCall, extra: `,"tools":[{"type":"function","function":{"name":"client_tool","parameters":{"type":"object"}}}]`, wantStatus: 200, wantRequests: 2, wantQuota: 1500, wantLogs: 2},
		{name: "mixed calls preserve artifacts and indexes in SSE", calls: validCall + `,` + clientCall, stream: true, includeUsage: true, extra: `,"tools":[{"type":"function","function":{"name":"client_tool","parameters":{"type":"object"}}}]`, wantStatus: 200, wantRequests: 2, wantQuota: 1500, wantLogs: 2},
		{name: "client handoff after image round preserves usage and artifacts", calls: validCall, clientAfterImage: true, extra: `,"tools":[{"type":"function","function":{"name":"client_tool","parameters":{"type":"object"}}}]`, wantStatus: 200, wantRequests: 3, wantQuota: 2000, wantLogs: 3},
		{name: "undeclared client tool prevents paid image execution", calls: validCall + `,` + clientCall, wantStatus: 502, wantRequests: 1, wantQuota: 500, wantLogs: 1},
		{name: "reserved tool collision is rejected before upstream", extra: `,"tools":[{"type":"function","function":{"name":"newapi_generate_image","parameters":{"type":"object"}}}]`, wantStatus: 400},

		{name: "multiple choices receive a clear compatibility error", extra: `,"n":2`, wantStatus: 400},
		{name: "null image quantity rejected", calls: strings.Replace(validCall, `\"n\":1`, `\"n\":null`, 1), wantStatus: 502, wantRequests: 1, wantQuota: 500, wantLogs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRelayHarness(t)
			if tc.useRedis {
				enableOrchestrationTestRedis(t)
			}
			if tc.inheritUserGroup {
				require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Update("group", "").Error)
			}
			var subscription model.UserSubscription
			if tc.subscriptionQuota > 0 {
				require.NoError(t, model.DB.AutoMigrate(&model.SubscriptionPlan{}))
				plan := model.SubscriptionPlan{Title: "Orchestration test", QuotaResetPeriod: model.SubscriptionResetNever, TotalAmount: tc.subscriptionQuota}
				require.NoError(t, model.DB.Create(&plan).Error)
				subscription = model.UserSubscription{UserId: h.userID, PlanId: plan.Id, AmountTotal: tc.subscriptionQuota, Status: "active", StartTime: common.GetTimestamp(), EndTime: common.GetTimestamp() + 3600}
				require.NoError(t, model.DB.Create(&subscription).Error)
				require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", h.userID).Update("setting", `{"billing_preference":"subscription_only"}`).Error)
			}
			var session *service.AuthBundle
			if tc.playground {
				require.NoError(t, model.DB.AutoMigrate(&model.UserSession{}))
				var err error
				session, err = service.CreateLoginSession(h.userID, "password", "127.0.0.1", "orchestration-test")
				require.NoError(t, err)
			}
			if tc.autoToken {
				oldAuto := setting.AutoGroups2JsonString()
				oldUsable := setting.UserUsableGroups2JSONString()
				oldMax := setting.GetMaxTokenAutoGroups()
				require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["default","vip"]`))
				require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP","auto":"Auto"}`))
				require.NoError(t, setting.UpdateMaxTokenAutoGroups("2"))
				t.Cleanup(func() {
					require.NoError(t, setting.UpdateAutoGroupsByJsonString(oldAuto))
					require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(oldUsable))
					require.NoError(t, setting.UpdateMaxTokenAutoGroups(fmt.Sprint(oldMax)))
				})
				require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Updates(map[string]any{"group": "auto", "auto_groups": tc.autoGroups}).Error)
			}
			oldPrices := ratio_setting.ModelPrice2JSONString()
			oldGroups := ratio_setting.GroupRatio2JSONString()
			oldRetry, oldDisable, oldQuotaUnit := common.RetryTimes, common.AutomaticDisableChannelEnabled, common.QuotaPerUnit
			oldReminders := common.QuotaRemindEnabled
			common.QuotaRemindEnabled = false
			common.RetryTimes, common.AutomaticDisableChannelEnabled, common.QuotaPerUnit = 2, false, 500000
			t.Cleanup(func() {
				common.QuotaRemindEnabled = oldReminders
				common.RetryTimes, common.AutomaticDisableChannelEnabled, common.QuotaPerUnit = oldRetry, oldDisable, oldQuotaUnit
				require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(oldPrices))
				require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldGroups))
			})
			prices := `{"` + primaryModel + `":0.001,"` + imageModel + `":0.002}`
			if tc.imageFallback {
				prices = `{"` + primaryModel + `":0.001,"` + imageModel + `":0.002,"` + fallbackImageModel + `":0.004}`
			}
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices))
			require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":1}`))
			primary := h.newChannel(constant.ChannelTypeOpenAI, "primary-key")
			primary.Models = primaryModel
			if tc.revokeAuto == "binding" {
				primary.Group = "default,vip"
			}
			h.install(t, primary)
			image := h.newChannel(constant.ChannelTypeOpenAI, "image-key")
			image.Models = imageModel
			if tc.revokeAuto == "binding" {
				image.Group = "default,vip"
			}
			if tc.imageOverride != "" {
				image.ParamOverride = &tc.imageOverride
			}
			require.NoError(t, image.Insert())
			if tc.imageFallback {
				fallback := h.newChannel(constant.ChannelTypeOpenAI, "image-backup-key")
				fallback.Models = fallbackImageModel
				require.NoError(t, fallback.Insert())
			}
			model.InitChannelCache()
			row := model.ModelOrchestration{PublicModel: publicModel, PrimaryModel: primaryModel, ImageEnabled: true, ImageModel: imageModel, Enabled: true}
			row.MaxToolRounds, row.MaxToolCalls, row.MaxImages = tc.maxRounds, tc.maxCalls, tc.maxImages
			if tc.imageFallback {
				row.ImageFallbackModels = []string{fallbackImageModel}
			}
			require.NoError(t, model.SaveModelOrchestration(&row, []string{"default"}))
			startingWallet, startingToken := 100_000_000, 100_000_000
			if tc.insufficientToken {
				startingToken = 750
				require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Update("remain_quota", startingToken).Error)
			}
			if tc.insufficientWallet {
				startingWallet = 750
				require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", h.userID).Update("quota", startingWallet).Error)
			}
			if tc.limitTokenToPublicModel || tc.limitTokenToOtherModel {
				modelLimit := publicModel
				if tc.limitTokenToOtherModel {
					modelLimit = "unrelated-model"
				}
				require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Updates(map[string]any{
					"model_limits_enabled": true,
					"model_limits":         modelLimit,
				}).Error)
			}

			h.upstream.respond = func(w http.ResponseWriter, attempt int, r capturedRequest) {
				w.Header().Set("Content-Type", "application/json")
				if attempt == 1 {
					switch tc.revokeAuto {
					case "permission":
						assert.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP"}`))
					case "token":
						assert.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Update("auto_groups", `["vip"]`).Error)
					case "global":
						assert.NoError(t, setting.UpdateAutoGroupsByJsonString(`["vip"]`))
					case "binding":
						updated := row
						assert.NoError(t, model.SaveModelOrchestration(&updated, []string{"vip"}))
					}
				}
				if tc.disableImageAfterPrimary && attempt == 1 {
					assert.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", image.Id).Update("status", common.ChannelStatusManuallyDisabled).Error)
					if !tc.skipChannelRefresh {
						model.InitChannelCache()
					}
				}
				if tc.revokeSession && attempt == 1 {
					_, err := model.RevokeUserSession(h.userID, session.Session.SID, "orchestration regression")
					assert.NoError(t, err)
				}
				if attempt == tc.revokeAt {
					switch tc.revokeIdentity {
					case "user":
						assert.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", h.userID).Update("status", common.UserStatusDisabled).Error)
					case "token":
						assert.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Update("status", common.TokenStatusDisabled).Error)
					case "expiry":
						assert.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Update("expired_time", 1).Error)
					case "model":
						assert.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Updates(map[string]any{"model_limits_enabled": true, "model_limits": "unrelated-model"}).Error)
					case "group":
						assert.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", h.userID).Update("group", "revoked-group").Error)
					case "ip":
						assert.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Update("allow_ips", "192.0.2.123/32").Error)
					}
				}
				preferredImageFailure := r.URL == "/v1/images/generations" && strings.Contains(r.Body, `"model":"`+imageModel+`"`) && (tc.imageError || tc.imageFallback)
				if (tc.retryInitial && attempt == 1) || preferredImageFailure || (tc.finalError && attempt == 3) {
					if tc.revokeImageFallback && preferredImageFailure {
						assert.NoError(t, model.DB.Model(&model.ModelOrchestration{}).Where("id = ?", row.Id).Update("image_fallbacks_json", "[]").Error)
					}
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"error":{"message":"temporary upstream failure","type":"server_error"}}`)
					return
				}
				if r.URL == "/v1/images/generations" {
					if tc.disablePrimaryAfterImage {
						assert.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", primary.Id).Update("status", common.ChannelStatusManuallyDisabled).Error)
						if !tc.skipChannelRefresh {
							model.InitChannelCache()
						}
					}

					if tc.disableAfterImage || tc.updateAfterImage {
						updated := row
						updated.Description = "changed while the request was running"
						updated.Enabled = !tc.disableAfterImage
						assert.NoError(t, model.SaveModelOrchestration(&updated, []string{"default"}))
					}
					if strings.Contains(r.Body, `"model":"`+fallbackImageModel+`"`) {
						assert.Equal(t, "image-backup-key", strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
					} else {
						assert.Equal(t, "image-key", strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
						assert.Contains(t, r.Body, `"model":"`+imageModel+`"`)
					}
					_, _ = io.WriteString(w, `{"created":1,"data":[{"url":"https://media.example/generated.png"}]}`)
					return
				}
				if tc.clientAfterImage && strings.Contains(r.Body, `"tool_call_id":"image_1"`) {
					_, _ = fmt.Fprintf(w, `{"id":"handoff","object":"chat.completion","created":1,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[%s]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`, primaryModel, clientCall)
					return
				}
				if tc.responseFormat != "" {
					var upstream dto.GeneralOpenAIRequest
					require.NoError(t, common.UnmarshalJsonStr(r.Body, &upstream))
					encoded, err := common.Marshal(upstream.ResponseFormat)
					require.NoError(t, err)
					assert.JSONEq(t, tc.responseFormat, string(encoded))
					if strings.Contains(r.Body, `"tool_call_id":"image_1"`) {
						_, _ = io.WriteString(w, `{"id":"final","object":"chat.completion","created":1,"model":"`+primaryModel+`","choices":[{"index":0,"message":{"role":"assistant","content":"{\"status\":\"done\"}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`)
						return
					}
				}
				if tc.plain || strings.Contains(r.Body, `"tool_call_id":"image_1"`) {
					if tc.plain {
						assert.NotContains(t, r.Body, "newapi_generate_image")
					}
					_, _ = io.WriteString(w, `{"id":"final","object":"chat.completion","created":1,"model":"`+primaryModel+`","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`)
					return
				}
				assert.Contains(t, r.Body, "newapi_generate_image")
				if strings.Contains(tc.extra, `"name":"client_tool"`) {
					assert.Contains(t, r.Body, `"name":"client_tool"`)
				}
				_, _ = fmt.Fprintf(w, `{"id":"plan","object":"chat.completion","created":1,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[%s]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`, primaryModel, tc.calls)
			}
			requestedModel := publicModel
			if tc.plain {
				requestedModel = primaryModel
			}
			streamOptions := ""
			if tc.includeUsage {
				streamOptions = `,"stream_options":{"include_usage":true}`
			}
			if tc.responseFormat != "" {
				streamOptions += `,"response_format":` + tc.responseFormat
			}
			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"draw a bird"}],"max_tokens":32,"stream":%t%s%s}`, requestedModel, tc.stream, streamOptions, tc.extra)
			var outcome relayOutcome
			if tc.playground {
				request, err := http.NewRequest(http.MethodPost, h.gateway.URL+"/pg/chat/completions", strings.NewReader(body))
				require.NoError(t, err)
				request.Header.Set("Authorization", "Bearer "+session.AccessToken)
				request.Header.Set("Content-Type", "application/json")
				response, err := http.DefaultClient.Do(request)
				require.NoError(t, err)
				received, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				h.waitIdle(t)
				outcome = relayOutcome{status: response.StatusCode, header: response.Header, body: string(received)}
			} else {
				outcome = h.post(t, "/v1/chat/completions", body)
			}
			refundCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, service.WaitBillingRefunds(refundCtx))
			assert.Equal(t, tc.wantStatus, outcome.status, outcome.body)
			assert.Len(t, h.upstream.captured(), tc.wantRequests)
			var user model.User
			var token model.Token
			require.NoError(t, model.DB.First(&user, h.userID).Error)
			require.NoError(t, model.DB.First(&token, h.tokenID).Error)
			if tc.subscriptionQuota > 0 {
				assert.Equal(t, startingWallet, user.Quota, "subscription-only requests must not debit the wallet")
				require.NoError(t, model.DB.First(&subscription, subscription.Id).Error)
				assert.Equal(t, int64(tc.wantQuota), subscription.AmountUsed, "subscription charges preserve completed steps and refund failed steps")
			} else {
				assert.Equal(t, tc.wantQuota, startingWallet-user.Quota, "wallet charge")
			}
			if tc.playground {
				assert.Equal(t, startingToken, token.RemainQuota, "dashboard calls charge the wallet without an API token")
			} else {
				assert.Equal(t, tc.wantQuota, startingToken-token.RemainQuota, "token charge")
			}
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id").Find(&logs).Error)
			require.Len(t, logs, tc.wantLogs)
			total := 0
			requestIDs := map[string]bool{}
			runID := ""
			for _, entry := range logs {
				total += entry.Quota
				assert.NotEmpty(t, entry.RequestId)
				assert.False(t, requestIDs[entry.RequestId], "each billed call has an independent idempotency key")
				requestIDs[entry.RequestId] = true
				var metadata struct {
					Orchestration *struct {
						RunID         string `json:"run_id"`
						PublicModel   string `json:"public_model"`
						CallType      string `json:"call_type"`
						Round         int    `json:"round"`
						ConfigVersion int64  `json:"config_version"`
					} `json:"orchestration"`
				}
				require.NoError(t, common.UnmarshalJsonStr(entry.Other, &metadata))
				if tc.plain {
					assert.Nil(t, metadata.Orchestration)
					continue
				}
				require.NotNil(t, metadata.Orchestration)
				assert.NotEmpty(t, metadata.Orchestration.RunID)
				if runID == "" {
					runID = metadata.Orchestration.RunID
				}
				assert.Equal(t, runID, metadata.Orchestration.RunID)
				assert.Equal(t, publicModel, metadata.Orchestration.PublicModel)
				assert.Positive(t, metadata.Orchestration.Round)
				assert.Equal(t, row.Version, metadata.Orchestration.ConfigVersion)
				if entry.ModelName == primaryModel {
					assert.Equal(t, "primary", metadata.Orchestration.CallType)
				} else {
					assert.Equal(t, "image_generation", metadata.Orchestration.CallType)
				}

			}
			assert.Equal(t, tc.wantQuota, total, "per-call logs reconcile with balances")
			if tc.responseFormat != "" && outcome.status == http.StatusOK {
				var content string
				if tc.stream {
					for line := range strings.SplitSeq(outcome.body, "\n") {
						payload, ok := strings.CutPrefix(line, "data: ")
						if !ok || payload == "[DONE]" {
							continue
						}
						var chunk struct {
							Choices []struct {
								Delta struct {
									Content string `json:"content"`
								} `json:"delta"`
							} `json:"choices"`
						}
						require.NoError(t, common.UnmarshalJsonStr(payload, &chunk))
						for _, choice := range chunk.Choices {
							content += choice.Delta.Content
						}
					}
				} else {
					var response dto.OpenAITextResponse
					require.NoError(t, common.UnmarshalJsonStr(outcome.body, &response))
					require.Len(t, response.Choices, 1)
					content = response.Choices[0].Message.StringContent()
				}
				assert.Equal(t, `{"status":"done"}`, content)
			}
			if outcome.status == 200 && !tc.plain {
				if strings.Contains(tc.extra, `"name":"client_tool"`) {
					assert.Contains(t, outcome.body, `"name":"client_tool"`)
					assert.NotContains(t, outcome.body, "newapi_generate_image")
					if tc.calls != clientCall {
						assert.Contains(t, outcome.body, "https://media.example/generated.png")
					}
				}
				if tc.stream {
					assert.Contains(t, outcome.header.Get("Content-Type"), "text/event-stream")
					assert.Equal(t, 1, strings.Count(outcome.body, "data: [DONE]"))
					assert.NotContains(t, outcome.body, "newapi_generate_image")
					if strings.Contains(tc.extra, `"name":"client_tool"`) {
						assert.Contains(t, outcome.body, `"index":0`)
						assert.Contains(t, outcome.body, `"name":"client_tool"`)
					}
					usageEvents := 0
					finishEvents := 0
					for line := range strings.SplitSeq(outcome.body, "\n") {
						payload, ok := strings.CutPrefix(line, "data: ")
						if !ok || payload == "[DONE]" {
							continue
						}
						var chunk dto.ChatCompletionsStreamResponse
						require.NoError(t, common.Unmarshal([]byte(payload), &chunk))
						assert.Equal(t, publicModel, chunk.Model)
						var rawChunk struct {
							Choices []struct {
								Delta struct {
									ToolCalls []struct {
										Index    *int   `json:"index"`
										ID       string `json:"id"`
										Function struct {
											Name      string `json:"name"`
											Arguments string `json:"arguments"`
										} `json:"function"`
									} `json:"tool_calls"`
								} `json:"delta"`
							} `json:"choices"`
						}
						require.NoError(t, common.Unmarshal([]byte(payload), &rawChunk))
						for _, choice := range rawChunk.Choices {
							for index, call := range choice.Delta.ToolCalls {
								require.NotNil(t, call.Index)
								assert.Equal(t, index, *call.Index)
								assert.Equal(t, "client_1", call.ID)
								assert.Equal(t, "client_tool", call.Function.Name)
								assert.JSONEq(t, `{"value":"kept"}`, call.Function.Arguments)
							}
						}
						if chunk.Usage != nil {
							usageEvents++
							assert.Empty(t, chunk.Choices)
							if strings.Contains(tc.extra, `"name":"client_tool"`) && !tc.clientAfterImage {
								assert.Equal(t, 6, chunk.Usage.TotalTokens)
							} else {
								assert.Equal(t, 12, chunk.Usage.TotalTokens)
							}
						}
						if chunk.IsFinished() {
							finishEvents++
						}
					}
					assert.Equal(t, 1, finishEvents)
					if tc.includeUsage {
						assert.Equal(t, 1, usageEvents)
					} else {
						assert.Zero(t, usageEvents)
					}
					return
				}
				var response dto.OpenAITextResponse
				require.NoError(t, common.Unmarshal([]byte(outcome.body), &response))
				assert.Equal(t, publicModel, response.Model)
				if strings.Contains(tc.extra, `"name":"client_tool"`) {
					if tc.clientAfterImage {
						assert.Equal(t, 12, response.Usage.TotalTokens)
					} else {
						assert.Equal(t, 6, response.Usage.TotalTokens)
					}
					assert.Contains(t, outcome.body, `"name":"client_tool"`)
					assert.NotContains(t, outcome.body, "newapi_generate_image")
				} else {
					assert.Equal(t, 12, response.Usage.TotalTokens)
					assert.NotContains(t, outcome.body, "newapi_generate_image")
				}
			}
		})
	}
}

func TestOrchestrationExecutionLimitsManagementAPI(t *testing.T) {
	setupRelayRouterTestDB(t)
	engine := gin.New()
	engine.POST("/orchestrations", controller.CreateModelOrchestration)
	engine.PUT("/orchestrations/:id", controller.UpdateModelOrchestration)
	body := `{"public_model":"limits-auto","primary_model":"text-main","max_tool_rounds":2,"max_tool_calls":3,"max_images":5,"timeout_seconds":60}`
	created := httptest.NewRecorder()
	engine.ServeHTTP(created, httptest.NewRequest(http.MethodPost, "/orchestrations", strings.NewReader(body)))
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	var response struct {
		Data model.ModelOrchestrationView `json:"data"`
	}
	require.NoError(t, common.Unmarshal(created.Body.Bytes(), &response))
	id := response.Data.Id
	require.Positive(t, id)
	assert.Equal(t, 2, response.Data.MaxToolRounds)
	assert.Equal(t, 3, response.Data.MaxToolCalls)
	assert.Equal(t, 5, response.Data.MaxImages)
	assert.Equal(t, 60, response.Data.TimeoutSeconds)
	assert.EqualValues(t, 1, response.Data.Version)

	for _, tc := range []struct {
		name, extra     string
		status, timeout int
	}{
		{"older client preserves saved limits", "", 200, 60},
		{"stale client cannot overwrite limits", `,"version":1,"timeout_seconds":10`, 409, 60},
		{"matching version can save", `,"version":2,"timeout_seconds":60`, 200, 60},
		{"zero version cannot bypass conflict detection", `,"version":0`, 409, 60},
		{"explicit zero restores timeout default", `,"timeout_seconds":0`, 200, 300},
		{"out of range is rejected", `,"timeout_seconds":601`, 400, 300},
		{"fractional count is rejected", `,"max_tool_calls":1.5`, 400, 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated := httptest.NewRecorder()
			engine.ServeHTTP(updated, httptest.NewRequest(http.MethodPut, fmt.Sprintf("/orchestrations/%d", id), strings.NewReader(`{"public_model":"limits-auto","primary_model":"text-main"`+tc.extra+`}`)))
			assert.Equal(t, tc.status, updated.Code, updated.Body.String())
			row, err := model.GetModelOrchestration(id)
			require.NoError(t, err)
			assert.Equal(t, tc.timeout, row.TimeoutSeconds)
			assert.Equal(t, 3, row.MaxToolCalls)
		})
	}
}

func TestOrchestrationRejectsUnsupportedProtocolBeforeUpstream(t *testing.T) {
	const publicModel = "orchestration-protocol-boundary"
	const primaryModel = "orchestration-protocol-primary"
	h := newRelayHarness(t)
	primary := h.newChannel(constant.ChannelTypeOpenAI, "primary-key")
	primary.Models = primaryModel
	require.NoError(t, primary.Insert())
	model.InitChannelCache()
	row := model.ModelOrchestration{
		PublicModel: publicModel, PrimaryModel: primaryModel,
		ImageEnabled: true, ImageModel: "orchestration-protocol-image", Enabled: true,
	}
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "orchestration-protocol-image", ChannelId: primary.Id, Enabled: true}).Error)
	require.NoError(t, model.SaveModelOrchestration(&row, []string{"default"}))

	outcome := h.post(t, "/v1/responses/compact", `{"model":"`+publicModel+`","input":"draw a cat"}`)
	assert.Equal(t, http.StatusNotImplemented, outcome.status, outcome.body)
	assert.Contains(t, outcome.body, "model orchestration currently supports only the Chat Completions API")
	assert.Empty(t, h.upstream.captured(), "unsupported protocols must not silently charge the primary model")
}

// TEST_ORCHESTRATION_REDIS_SERVER selects a real redis-server executable. Each
// test owns a separate socket and process, and never connects to an existing DB.
func enableOrchestrationTestRedis(t *testing.T) {
	t.Helper()
	options := &redis.Options{}
	if executable := os.Getenv("TEST_ORCHESTRATION_REDIS_SERVER"); executable != "" {
		directory, err := os.MkdirTemp("/tmp", "orch-redis-")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, os.RemoveAll(directory)) })
		options.Network, options.Addr = "unix", filepath.Join(directory, "redis.sock")
		output, err := os.Create(filepath.Join(directory, "server.log"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, output.Close()) })
		command := exec.Command(executable, "--port", "0", "--unixsocket", options.Addr, "--unixsocketperm", "700", "--save", "", "--appendonly", "no", "--dir", directory)
		command.Stdout, command.Stderr = output, output
		require.NoError(t, command.Start())
		t.Cleanup(func() {
			require.NoError(t, command.Process.Signal(os.Interrupt))
			require.NoError(t, command.Wait())
		})
	} else {
		options.Addr = miniredis.RunT(t).Addr()
	}
	client := redis.NewClient(options)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	require.Eventually(t, func() bool { return client.Ping(context.Background()).Err() == nil }, 5*time.Second, 10*time.Millisecond)
	previousEnabled, previousClient := common.RedisEnabled, common.RDB
	common.RedisEnabled, common.RDB = true, client
	t.Cleanup(func() { common.RedisEnabled, common.RDB = previousEnabled, previousClient })
}

func TestOrchestrationConcurrentQuotaReservations(t *testing.T) {
	for _, useRedis := range []bool{false, true} {
		for _, limitedBalance := range []string{"wallet", "token"} {
			t.Run(fmt.Sprintf("redis=%t/%s", useRedis, limitedBalance), func(t *testing.T) {
				h := newRelayHarness(t)
				if useRedis {
					enableOrchestrationTestRedis(t)
				}
				oldPrices := ratio_setting.ModelPrice2JSONString()
				oldUnit, oldReminders := common.QuotaPerUnit, common.QuotaRemindEnabled
				oldTrust := operation_setting.GetQuotaSetting().TrustQuotaUSD
				common.QuotaPerUnit, common.QuotaRemindEnabled = 500000, false
				// Even a trusted account must reserve autonomous calls before submission.
				operation_setting.GetQuotaSetting().TrustQuotaUSD = 0.0001
				t.Cleanup(func() {
					common.QuotaPerUnit, common.QuotaRemindEnabled = oldUnit, oldReminders
					operation_setting.GetQuotaSetting().TrustQuotaUSD = oldTrust
					require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(oldPrices))
				})
				require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"concurrent-primary":0.001,"concurrent-image":0.002}`))
				primary := h.newChannel(constant.ChannelTypeOpenAI, "primary-key")
				primary.Models = "concurrent-primary"
				h.install(t, primary)
				image := h.newChannel(constant.ChannelTypeOpenAI, "image-key")
				image.Models = "concurrent-image"
				require.NoError(t, image.Insert())
				model.InitChannelCache()
				row := model.ModelOrchestration{PublicModel: "concurrent-orchestration", PrimaryModel: primary.Models, ImageEnabled: true, ImageModel: image.Models, Enabled: true}
				require.NoError(t, model.SaveModelOrchestration(&row, []string{"default"}))
				wallet, token := 100000, 100000
				if limitedBalance == "wallet" {
					wallet = 2000
				} else {
					token = 2000
				}
				require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", h.userID).Update("quota", wallet).Error)
				require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", h.tokenID).Update("remain_quota", token).Error)
				// Hold both planning calls, then the first image, so the second request
				// attempts to reserve the same remaining quota before the image settles.
				primaryArrived := make(chan struct{}, 2)
				releasePrimary := make(chan struct{})
				imageArrived := make(chan struct{}, 2)
				releaseImage := make(chan struct{})
				var primaryOnce, imageOnce sync.Once
				t.Cleanup(func() { primaryOnce.Do(func() { close(releasePrimary) }); imageOnce.Do(func() { close(releaseImage) }) })
				h.upstream.respond = func(w http.ResponseWriter, _ int, request capturedRequest) {
					w.Header().Set("Content-Type", "application/json")
					if request.URL == "/v1/images/generations" {
						imageArrived <- struct{}{}
						<-releaseImage
						_, _ = io.WriteString(w, `{"created":1,"data":[{"url":"https://media.example/concurrent.png"}]}`)
						return
					}
					if strings.Contains(request.Body, `"tool_call_id"`) {
						_, _ = io.WriteString(w, `{"id":"final","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`)
						return
					}
					primaryArrived <- struct{}{}
					<-releasePrimary
					_, _ = io.WriteString(w, `{"id":"plan","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"image_1","type":"function","function":{"name":"newapi_generate_image","arguments":"{\"prompt\":\"a bird\",\"n\":1}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`)
				}
				outcomes := make(chan relayOutcome, 2)
				for range 2 {
					go func() {
						request, err := http.NewRequest(http.MethodPost, h.gateway.URL+"/v1/chat/completions", strings.NewReader(`{"model":"concurrent-orchestration","messages":[{"role":"user","content":"draw a bird"}],"max_tokens":32}`))
						if err != nil {
							outcomes <- relayOutcome{body: err.Error()}
							return
						}
						request.Header.Set("Authorization", "Bearer "+relayTestToken)
						request.Header.Set("Content-Type", "application/json")
						response, err := http.DefaultClient.Do(request)
						if err != nil {
							outcomes <- relayOutcome{body: err.Error()}
							return
						}
						body, err := io.ReadAll(response.Body)
						_ = response.Body.Close()
						if err != nil {
							outcomes <- relayOutcome{body: err.Error()}
							return
						}
						outcomes <- relayOutcome{status: response.StatusCode, body: string(body)}
					}()
				}
				deadline, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				for range 2 {
					select {
					case <-primaryArrived:
					case <-deadline.Done():
						t.Fatal("both planning requests must arrive")
					}
				}
				primaryOnce.Do(func() { close(releasePrimary) })
				select {
				case <-imageArrived:
				case <-deadline.Done():
					t.Fatal("first image request must arrive")
				}
				var results []relayOutcome
				select {
				case result := <-outcomes:
					results = append(results, result)
				case <-imageArrived:
					assert.Fail(t, "two image submissions consumed the same quota reservation")
				case <-deadline.Done():
					t.Fatal("second request must be admitted or rejected")
				}
				imageOnce.Do(func() { close(releaseImage) })
				for len(results) < 2 {
					select {
					case result := <-outcomes:
						results = append(results, result)
					case <-deadline.Done():
						t.Fatal("requests must complete")
					}
				}
				h.waitIdle(t)
				require.NoError(t, service.WaitBillingRefunds(deadline))
				for _, result := range results {
					assert.Equal(t, http.StatusForbidden, result.status, result.body)
				}
				assert.Len(t, h.upstream.captured(), 3, "two planning calls and only one image may be billed")
				var user model.User
				var savedToken model.Token
				require.NoError(t, model.DB.First(&user, h.userID).Error)
				require.NoError(t, model.DB.First(&savedToken, h.tokenID).Error)
				assert.Equal(t, wallet-2000, user.Quota)
				assert.Equal(t, token-2000, savedToken.RemainQuota)
				var logs []model.Log
				require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
				require.Len(t, logs, 3)
				total := 0
				for _, log := range logs {
					total += log.Quota
				}
				assert.Equal(t, 2000, total)
			})
		}
	}
}
