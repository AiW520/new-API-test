package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	hostdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type orchestrationTransport func(*http.Request) (*http.Response, error)

func (transport orchestrationTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestOrchestrationToolSchemaAndImageOutput(t *testing.T) {
	tool := orchestrationTool()
	assert.Equal(t, "function", tool.Type)
	assert.Equal(t, internalGenerateImageTool, tool.Function.Name)
	var schema map[string]any
	require.NoError(t, common.Unmarshal(tool.Function.Parameters, &schema))
	assert.Equal(t, "object", schema["type"])
	assert.Equal(t, []any{"prompt"}, schema["required"])
	assert.Equal(t, false, schema["additionalProperties"])

	response := &dto.ImageResponse{Data: []dto.ImageData{
		{Url: "https://media.example/one.png"},
		{Url: "https://media.example/two.png"},
		{B64Json: "not-returned-as-a-link"},
	}}
	assert.Equal(t, "![Generated image](https://media.example/one.png)\n\n![Generated image](https://media.example/two.png)", imageMarkdownLinks(response))
	assert.Empty(t, imageMarkdownLinks(&dto.ImageResponse{Data: []dto.ImageData{{B64Json: "private-data"}}}))
}

func TestOrchestrationSupportsOnlyChatCompletions(t *testing.T) {
	for _, tc := range []struct {
		format types.RelayFormat
		want   bool
	}{
		{format: types.RelayFormatOpenAI, want: true},
		{format: types.RelayFormatOpenAIResponses},
		{format: types.RelayFormatOpenAIResponsesCompaction},
		{format: types.RelayFormatClaude},
		{format: types.RelayFormatGemini},
		{format: types.RelayFormatOpenAIAudio},
	} {
		assert.Equal(t, tc.want, IsOrchestrationRelayFormatSupported(tc.format), tc.format)
	}
}

func TestOrchestrationResponseDoesNotDuplicateImageURLWithDifferentMarkdown(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("orchestration_public_model", "creative-auto")
	response := &dto.OpenAITextResponse{
		Id: "chatcmpl_output",
		Choices: []dto.OpenAITextResponseChoice{{
			Message:      dto.Message{Role: "assistant", Content: "Here is the result: ![image](https://media.example/generated.png)"},
			FinishReason: "stop",
		}},
	}
	require.Nil(t, writeOrchestrationResponse(c, response, &dto.Usage{}, []string{"![Generated image](https://media.example/generated.png)"}))
	assert.NotContains(t, recorder.Body.String(), "![Generated image]")
	assert.Contains(t, recorder.Body.String(), "![image](https://media.example/generated.png)")
}

func TestOrchestrationResponseAddsGeneratedURLWhenOnlyURLPrefixExists(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("orchestration_public_model", "creative-auto")
	response := &dto.OpenAITextResponse{
		Id: "chatcmpl_output",
		Choices: []dto.OpenAITextResponseChoice{{
			Message:      dto.Message{Role: "assistant", Content: "![preview](https://media.example/generated.png.thumbnail)"},
			FinishReason: "stop",
		}},
	}
	require.Nil(t, writeOrchestrationResponse(c, response, &dto.Usage{}, []string{"![Generated image](https://media.example/generated.png)"}))
	assert.Contains(t, recorder.Body.String(), "![preview](https://media.example/generated.png.thumbnail)")
	assert.Contains(t, recorder.Body.String(), "![Generated image](https://media.example/generated.png)")
}

func TestOrchestrationStructuredResponsePreservesJSONContent(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			c.Set("orchestration_public_model", "creative-auto")
			c.Set("orchestration_structured_response", true)
			c.Set("orchestration_stream_response", stream)
			content := `{"image":"https://media.example/generated.png"}`
			response := &dto.OpenAITextResponse{Id: "structured", Choices: []dto.OpenAITextResponseChoice{{
				Message: dto.Message{Role: "assistant", Content: content}, FinishReason: "stop",
			}}}
			require.Nil(t, writeOrchestrationResponse(c, response, &dto.Usage{}, []string{"![Generated image](https://media.example/generated.png)"}))
			assert.Equal(t, content, response.Choices[0].Message.StringContent())
			assert.NotContains(t, recorder.Body.String(), "![Generated image]")
			if stream {
				assert.Equal(t, 1, strings.Count(recorder.Body.String(), "[DONE]"))
			} else {
				var received dto.OpenAITextResponse
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &received))
				assert.JSONEq(t, content, received.Choices[0].Message.StringContent())
			}
		})
	}
}

func TestOrchestrationEditToolInputValidation(t *testing.T) {
	tool := orchestrationEditTool()
	assert.Equal(t, internalEditImageTool, tool.Function.Name)
	var schema map[string]any
	require.NoError(t, common.Unmarshal(tool.Function.Parameters, &schema))
	assert.Equal(t, false, schema["additionalProperties"])

	args, err := parseOrchestrationEditArguments(`{"prompt":"remove the background"}`)
	require.NoError(t, err)
	assert.Equal(t, uint(0), *args.ImageIndex)
	assert.Equal(t, "remove the background", args.Prompt)

	for _, raw := range []string{
		`{"prompt":""}`,
		`{"prompt":"edit","image_index":4}`,
		`{"prompt":"edit","model":"untrusted-model"}`,
		`{"prompt":"edit","image_index":null}`,
		`{"prompt":"edit","image_index":18446744073709551615}`,
	} {
		_, err := parseOrchestrationEditArguments(raw)
		assert.Error(t, err, raw)
	}
}

func TestOrchestrationAttachedImagesAcceptBoundedInlineAndPublicHTTPSImages(t *testing.T) {
	messages := []dto.Message{
		{Role: "user", Content: []any{
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://public.example/image.png"}},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR4nGNgAAIAAAUAAXpeqz8AAAAASUVORK5CYII="}},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "http://public.example/image.png"}},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://127.0.0.1/image.png"}},
		}},
		{Role: "assistant", Content: "image from another turn should not be selected"},
	}
	images := orchestrationAttachedImages(messages)
	require.Len(t, images, 2)
	assert.Equal(t, "https://public.example/image.png", images[0].URL)
	assert.Equal(t, "image/png", images[1].MediaType)

	messages = append(messages, dto.Message{Role: "user", Content: []any{
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR4nGNgAAIAAAUAAXpeqz8AAAAASUVORK5CYII="}},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/svg+xml;base64,PHN2Zz4="}},
	}})
	images = orchestrationAttachedImages(messages)
	require.Len(t, images, 1)
	assert.Equal(t, "image/png", images[0].MediaType)
	assert.True(t, bytes.HasPrefix(images[0].Data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}))

	assert.Empty(t, orchestrationAttachedImages([]dto.Message{{Role: "user", Content: []any{
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
	}}}))
}

func TestParseOrchestrationFetchedImageRequiresSupportedRasterBytes(t *testing.T) {
	var imageData bytes.Buffer
	require.NoError(t, png.Encode(&imageData, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	parsedImage, ok := parseOrchestrationFetchedImage(imageData.Bytes())
	require.True(t, ok)
	assert.Equal(t, "image/png", parsedImage.MediaType)
	assert.Equal(t, ".png", parsedImage.Extension)
	_, ok = parseOrchestrationFetchedImage([]byte("<html>not an image</html>"))
	assert.False(t, ok)
}

func TestOrchestrationInlineImageRequiresMatchingTypeAndBoundedDimensions(t *testing.T) {
	var encoded bytes.Buffer
	require.NoError(t, png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	valid := encoded.Bytes()
	oversized := bytes.Clone(valid)
	binary.BigEndian.PutUint32(oversized[16:20], 32769)
	binary.BigEndian.PutUint32(oversized[29:33], crc32.ChecksumIEEE(oversized[12:29]))
	for _, tc := range []struct {
		name, mediaType string
		data            []byte
		want            bool
	}{
		{"valid PNG", "image/png", valid, true},
		{"signature without image header", "image/png", valid[:8], false},
		{"mismatched media type", "image/jpeg", valid, false},
		{"oversized dimensions", "image/png", oversized, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parsed, ok := parseOrchestrationDataImage("data:" + tc.mediaType + ";base64," + base64.StdEncoding.EncodeToString(tc.data))
			require.Equal(t, tc.want, ok)
			if tc.want {
				assert.Equal(t, tc.data, parsed.Data)
			}
		})
	}
}

func TestResolveOrchestrationInputImageFetchesRemoteImageOnlyWhenRequested(t *testing.T) {
	var imageData bytes.Buffer
	require.NoError(t, png.Encode(&imageData, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	image := orchestrationInputImage{URL: "https://media.example/input.png"}
	fetchedURL := ""
	resolved, err := resolveOrchestrationInputImage(context.Background(), image, func(_ context.Context, rawURL string) ([]byte, error) {
		fetchedURL = rawURL
		return imageData.Bytes(), nil
	})
	require.NoError(t, err)
	assert.Equal(t, image.URL, fetchedURL)
	assert.Equal(t, "image/png", resolved.MediaType)
	assert.Equal(t, imageData.Bytes(), resolved.Data)
}

func TestOrchestrationImageEditBodyUsesMultipartAndSelectedImage(t *testing.T) {
	image := orchestrationInputImage{Data: []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, MediaType: "image/png", Extension: ".png"}
	body, contentType, err := orchestrationImageEditBody("image-model", orchestrationEditArguments{Prompt: "remove background", Size: "1024x1024"}, image)
	require.NoError(t, err)
	mediaType, parameters, err := mime.ParseMediaType(contentType)
	require.NoError(t, err)
	assert.Equal(t, "multipart/form-data", mediaType)
	reader := multipart.NewReader(bytes.NewReader(body), parameters["boundary"])
	form, err := reader.ReadForm(int64(len(image.Data) + 1024))
	require.NoError(t, err)
	defer form.RemoveAll()
	assert.Equal(t, "image-model", form.Value["model"][0])
	assert.Equal(t, "remove background", form.Value["prompt"][0])
	assert.Equal(t, "1024x1024", form.Value["size"][0])
	files := form.File["image"]
	require.Len(t, files, 1)
	file, err := files[0].Open()
	require.NoError(t, err)
	defer file.Close()
	data, err := io.ReadAll(file)
	require.NoError(t, err)
	assert.Equal(t, image.Data, data)
}

func TestOrchestrationImageFailoverRequiresKnownRejection(t *testing.T) {
	tests := []struct {
		name string
		err  *types.NewAPIError
		want bool
	}{
		{name: "no eligible channel", err: types.NewErrorWithStatusCode(io.EOF, types.ErrorCodeGetChannelFailed, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry()), want: true},
		{name: "provider rate limit", err: types.NewErrorWithStatusCode(io.EOF, types.ErrorCodeBadResponseStatusCode, http.StatusTooManyRequests), want: true},
		{name: "provider unavailable", err: types.NewErrorWithStatusCode(io.EOF, types.ErrorCodeBadResponseStatusCode, http.StatusServiceUnavailable), want: true},
		{name: "gateway timeout is ambiguous", err: types.NewErrorWithStatusCode(io.EOF, types.ErrorCodeBadResponseStatusCode, http.StatusGatewayTimeout), want: false},
		{name: "network failure is ambiguous", err: types.NewErrorWithStatusCode(io.EOF, types.ErrorCodeDoRequestFailed, http.StatusBadGateway), want: false},
		{name: "content rejection is final", err: types.NewErrorWithStatusCode(io.EOF, types.ErrorCodeBadResponseStatusCode, http.StatusForbidden), want: false},
		{name: "explicit skip retry is final", err: types.NewErrorWithStatusCode(io.EOF, types.ErrorCodeBadResponseStatusCode, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry()), want: false},
		{name: "nil error", err: nil, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, orchestrationImageMayFailover(test.err))
		})
	}
}

func TestOrchestrationImageModelListUsesFrozenFallbackSnapshot(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("orchestration_image_model", "image-primary")
	fallbacks := []string{"image-first", "image-second"}
	c.Set("orchestration_image_fallback_models", fallbacks)

	models := orchestrationImageModels(c)
	fallbacks[0] = "changed-after-snapshot"
	assert.Equal(t, []string{"image-primary", "image-first", "image-second"}, models)
}

func TestOrchestrationCallContextIsolatesBodyAndRoutingPath(t *testing.T) {
	parent, _ := gin.CreateTestContext(httptest.NewRecorder())
	parent.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"public"}`))
	parentStorage, err := common.CreateBodyStorage([]byte(`{"model":"public"}`))
	require.NoError(t, err)
	parent.Set(common.KeyBodyStorage, parentStorage)
	t.Cleanup(func() { _ = parentStorage.Close() })
	constraints := &hostdto.ChannelConstraints{
		Pins:    []hostdto.ChannelPin{{ChannelId: 7}},
		Filters: []hostdto.ChannelFilter{{Kind: hostdto.FilterRequestPath, RequestPath: "/v1/chat/completions"}},
	}
	common.SetContextKey(parent, constant.ContextKeyChannelConstraints, constraints)

	child, closeBody, apiErr := orchestrationCallContext(parent, http.MethodPost, "/v1/images/generations", []byte(`{"model":"image"}`))
	require.Nil(t, apiErr)
	t.Cleanup(closeBody)
	assert.Equal(t, "/v1/images/generations", child.Request.URL.Path)
	assert.Equal(t, int64(len(`{"model":"image"}`)), child.Request.ContentLength)
	childStorage, err := common.GetBodyStorage(child)
	require.NoError(t, err)
	childBytes, err := childStorage.Bytes()
	require.NoError(t, err)
	assert.JSONEq(t, `{"model":"image"}`, string(childBytes))
	parentBytes, err := parentStorage.Bytes()
	require.NoError(t, err)
	assert.JSONEq(t, `{"model":"public"}`, string(parentBytes))
	childConstraints, ok := common.GetContextKeyType[*hostdto.ChannelConstraints](child, constant.ContextKeyChannelConstraints)
	require.True(t, ok)
	assert.NotSame(t, constraints, childConstraints)
	assert.Equal(t, "/v1/images/generations", childConstraints.Filters[0].RequestPath)
	assert.Equal(t, 7, childConstraints.Pins[0].ChannelId)
	assert.Equal(t, "/v1/chat/completions", constraints.Filters[0].RequestPath)
}

func TestOrchestrationImageLinksRejectUnsafeURLs(t *testing.T) {
	for _, raw := range []string{
		"javascript:alert(1)",
		"data:image/png;base64,AAAA",
		"https://user:password@example.test/image.png",
		"https://example.test/image.png)\n[click](https://evil.test)",
		"//example.test/image.png",
		"http://127.0.0.1/image.png",
		"http://[::ffff:127.0.0.1]/image.png",
		"http://[ff02::1]/image.png",
		"http://192.0.2.1/image.png",
	} {
		assert.Empty(t, imageMarkdownLinks(&dto.ImageResponse{Data: []dto.ImageData{{Url: raw}}}), raw)
	}
	assert.Equal(t, "![Generated image](https://media.example/image.png)", imageMarkdownLinks(&dto.ImageResponse{Data: []dto.ImageData{{Url: "https://media.example/image.png"}}}))
}

func TestDecodeOrchestrationImageResponseSupportsObjectData(t *testing.T) {
	response, err := decodeOrchestrationImageResponse([]byte(`{"created":1,"data":{"url":"https://media.example/one.png"}}`))
	require.NoError(t, err)
	require.Len(t, response.Data, 1)
	assert.Equal(t, "https://media.example/one.png", response.Data[0].Url)
	_, err = decodeOrchestrationImageResponse([]byte(`{"data":[{"url":"javascript:alert(1)"}]}`))
	assert.Error(t, err)
}

func TestOrchestrationCallContextMakesBodyReadable(t *testing.T) {
	parent, _ := gin.CreateTestContext(httptest.NewRecorder())
	parent.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	child, closeBody, apiErr := orchestrationCallContext(parent, http.MethodPost, "/v1/images/generations", []byte(`{"model":"image"}`))
	require.Nil(t, apiErr)
	t.Cleanup(closeBody)
	body, err := io.ReadAll(child.Request.Body)
	require.NoError(t, err)
	assert.JSONEq(t, `{"model":"image"}`, string(body))
}

func TestOrchestrationMockUpstreamChatToImage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousDB := model.DB
	previousDatabaseType := common.MainDatabaseType()
	previousMemoryCache := common.MemoryCacheEnabled
	previousLogConsume := common.LogConsumeEnabled
	previousMasterNode := common.IsMasterNode
	previousRedisEnabled := common.RedisEnabled
	previousSQLitePath := common.SQLitePath
	previousSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")
	common.SQLitePath = filepath.Join(t.TempDir(), "orchestration-test.db")
	common.IsMasterNode = true
	_ = os.Unsetenv("SQL_DSN")
	require.NoError(t, model.InitDB())
	db := model.DB
	user := &model.User{Username: "orchestration-mock-test", Group: "default", Quota: 100000}
	require.NoError(t, db.Create(user).Error)
	token := &model.Token{UserId: user.Id, Key: "orchestration-mock-token", Name: "fixture", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100000, Group: "default"}
	require.NoError(t, db.Create(token).Error)
	model.DB = db
	common.MemoryCacheEnabled = false
	common.LogConsumeEnabled = false
	common.RedisEnabled = false
	t.Cleanup(func() {
		if sqlDB, dbErr := db.DB(); dbErr == nil {
			_ = sqlDB.Close()
		}
		model.DB = previousDB
		common.SetMainDatabaseType(previousDatabaseType)
		common.MemoryCacheEnabled = previousMemoryCache
		common.LogConsumeEnabled = previousLogConsume
		common.IsMasterNode = previousMasterNode
		common.RedisEnabled = previousRedisEnabled
		common.SQLitePath = previousSQLitePath
		if hadSQLDSN {
			_ = os.Setenv("SQL_DSN", previousSQLDSN)
		} else {
			_ = os.Unsetenv("SQL_DSN")
		}
	})

	type capturedEditRequest struct {
		contentType string
		body        []byte
	}
	imageRequests := make(chan []byte, 8)
	imageEditRequests := make(chan capturedEditRequest, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			http.Error(w, readErr.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			var request dto.GeneralOpenAIRequest
			if err := common.Unmarshal(body, &request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if request.Model != "text-main" || len(request.Tools) == 0 || request.Tools[0].Function.Name != internalGenerateImageTool {
				http.Error(w, "virtual model or internal tool was not mapped", http.StatusBadRequest)
				return
			}
			if strings.Contains(string(body), "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR4nGNgAAIAAAUAAXpeqz8AAAAASUVORK5CYII=") {
				if len(request.Tools) != 2 || request.Tools[1].Function.Name != internalEditImageTool {
					http.Error(w, "attached image edit tool was not injected", http.StatusBadRequest)
					return
				}
				if strings.Contains(string(body), `"tool_call_id":"call_edit_1"`) {
					_, _ = io.WriteString(w, `{"id":"chatcmpl_edit_final","object":"chat.completion","model":"text-main","choices":[{"index":0,"message":{"role":"assistant","content":"edited"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`)
					return
				}
				_, _ = io.WriteString(w, `{"id":"chatcmpl_edit","object":"chat.completion","model":"text-main","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_edit_1","type":"function","function":{"name":"newapi_edit_image","arguments":"{\"prompt\":\"remove the background\",\"image_index\":0,\"size\":\"1024x1024\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`)
				return
			}
			if len(request.Tools) != 1 {
				http.Error(w, "unexpected edit tool without an attached image", http.StatusBadRequest)
				return
			}
			if strings.Contains(string(body), `"tool_call_id":"call_image_1"`) {
				_, _ = io.WriteString(w, `{"id":"chatcmpl_test_final","object":"chat.completion","model":"text-main","choices":[{"index":0,"message":{"role":"assistant","content":"![Generated image](https://media.example/generated.png)"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`)
			} else {
				_, _ = io.WriteString(w, `{"id":"chatcmpl_test","object":"chat.completion","model":"text-main","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_image_1","type":"function","function":{"name":"newapi_generate_image","arguments":"{\"prompt\":\"draw a blue bird\",\"n\":1}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`)
			}
		case "/v1/images/generations":
			imageRequests <- body
			_, _ = io.WriteString(w, `{"created":1,"data":[{"url":"https://media.example/generated.png"}]}`)
		case "/v1/images/edits":
			imageEditRequests <- capturedEditRequest{contentType: r.Header.Get("Content-Type"), body: body}
			_, _ = io.WriteString(w, `{"created":1,"data":[{"url":"https://media.example/edited.png"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	service.InitHttpClient()

	previousPrices := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices)) })
	previousRatios := ratio_setting.ModelRatio2JSONString()
	previousGroupRatios := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(previousGroupRatios))
	})
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"image-main":0.04}`))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"text-main":1}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1}`))
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled {
		t.Fatal("global pass-through mode must be disabled for this relay test")
	}

	imageBaseURL := upstream.URL
	imageChannel := &model.Channel{
		Type: constant.ChannelTypeOpenAI, Key: "image-fixture-key", Status: common.ChannelStatusEnabled,
		Name: "orchestration-image-fixture", BaseURL: &imageBaseURL, Models: "image-main", Group: "default",
	}
	require.NoError(t, db.Create(imageChannel).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "default", Model: "image-main", ChannelId: imageChannel.Id, Enabled: true}).Error)
	orchestration := &model.ModelOrchestration{PublicModel: "creative-auto", PrimaryModel: "text-main", Enabled: true, ImageModel: "image-main", ImageEnabled: true, ImageEditEnabled: true}
	require.NoError(t, orchestration.SetGroups([]string{"default"}))
	require.NoError(t, db.Create(orchestration).Error)

	primaryBaseURL := upstream.URL
	primaryChannel := &model.Channel{
		Id: 9001, Type: constant.ChannelTypeOpenAI, Key: "primary-fixture-key", Status: common.ChannelStatusEnabled,
		Name: "orchestration-primary-fixture", BaseURL: &primaryBaseURL, Models: "text-main", Group: "default",
	}
	require.NoError(t, db.Create(primaryChannel).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "default", Model: "text-main", ChannelId: primaryChannel.Id, Enabled: true}).Error)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"creative-auto","messages":[{"role":"user","content":"draw a blue bird"}],"stream":false}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("orchestration_public_model", "creative-auto")
	c.Set("orchestration_primary_model", "text-main")
	c.Set("orchestration_image_model", "image-main")
	c.Set("orchestration_image_enabled", true)
	c.Set("orchestration_id", orchestration.Id)
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "creative-auto")
	common.SetContextKey(c, constant.ContextKeyUserId, user.Id)
	common.SetContextKey(c, constant.ContextKeyTokenId, token.Id)
	common.SetContextKey(c, constant.ContextKeyTokenKey, token.Key)
	common.SetContextKey(c, constant.ContextKeyTokenUnlimited, false)
	c.Set("token_quota", token.RemainQuota)
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	require.Nil(t, middleware.SetupContextForSelectedChannel(c, primaryChannel, "text-main"))

	var request dto.GeneralOpenAIRequest
	require.NoError(t, common.Unmarshal([]byte(`{"model":"creative-auto","messages":[{"role":"user","content":"draw a blue bird"}],"stream":false}`), &request))
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &request, nil)
	require.NoError(t, err)
	info.OriginModelName = "creative-auto"
	info.BillingModelName = "text-main"
	info.UserId = user.Id
	info.UserQuota = user.Quota
	info.TokenId = token.Id
	info.TokenKey = token.Key
	apiErr := PrepareRequestBilling(c, info)
	require.Nil(t, apiErr)

	apiErr = TextHelper(c, info)
	require.Nil(t, apiErr)
	require.Len(t, imageRequests, 1)
	var sentImageRequest dto.ImageRequest
	require.NoError(t, common.Unmarshal(<-imageRequests, &sentImageRequest))
	assert.Equal(t, "image-main", sentImageRequest.Model)
	assert.Equal(t, "draw a blue bird", sentImageRequest.Prompt)
	var updatedUser model.User
	require.NoError(t, db.First(&updatedUser, user.Id).Error)
	assert.Less(t, updatedUser.Quota, user.Quota, "the mock loop should settle both primary and image charges")
	assert.Equal(t, "creative-auto", func() string {
		var response dto.OpenAITextResponse
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
		require.Len(t, response.Choices, 1)
		assert.Equal(t, "creative-auto", response.Model)
		assert.Equal(t, "stop", response.Choices[0].FinishReason)
		assert.Empty(t, response.Choices[0].Message.ToolCalls)
		assert.Contains(t, response.Choices[0].Message.StringContent(), "https://media.example/generated.png")
		return response.Model
	}())

	editRequestBody := `{"model":"creative-auto","messages":[{"role":"user","content":[{"type":"text","text":"remove the background"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR4nGNgAAIAAAUAAXpeqz8AAAAASUVORK5CYII="}}]}],"stream":false}`
	editRecorder := httptest.NewRecorder()
	editContext, _ := gin.CreateTestContext(editRecorder)
	editContext.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(editRequestBody))
	editContext.Request.Header.Set("Content-Type", "application/json")
	editContext.Set("orchestration_public_model", "creative-auto")
	editContext.Set("orchestration_primary_model", "text-main")
	editContext.Set("orchestration_image_model", "image-main")
	editContext.Set("orchestration_image_enabled", true)
	editContext.Set("orchestration_image_edit_enabled", true)
	editContext.Set("orchestration_id", orchestration.Id)
	common.SetContextKey(editContext, constant.ContextKeyOriginalModel, "creative-auto")
	common.SetContextKey(editContext, constant.ContextKeyUserId, user.Id)
	common.SetContextKey(editContext, constant.ContextKeyTokenId, token.Id)
	common.SetContextKey(editContext, constant.ContextKeyTokenKey, token.Key)
	common.SetContextKey(editContext, constant.ContextKeyTokenUnlimited, false)
	editContext.Set("token_quota", token.RemainQuota)
	common.SetContextKey(editContext, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(editContext, constant.ContextKeyTokenGroup, "default")
	common.SetContextKey(editContext, constant.ContextKeyUserGroup, "default")
	require.Nil(t, middleware.SetupContextForSelectedChannel(editContext, primaryChannel, "text-main"))
	var editRequest dto.GeneralOpenAIRequest
	require.NoError(t, common.Unmarshal([]byte(editRequestBody), &editRequest))
	editInfo, err := relaycommon.GenRelayInfo(editContext, types.RelayFormatOpenAI, &editRequest, nil)
	require.NoError(t, err)
	editInfo.OriginModelName = "creative-auto"
	editInfo.BillingModelName = "text-main"
	editInfo.UserId = user.Id
	editInfo.UserQuota = user.Quota
	editInfo.TokenId = token.Id
	editInfo.TokenKey = token.Key
	require.Nil(t, PrepareRequestBilling(editContext, editInfo))
	require.Nil(t, TextHelper(editContext, editInfo))
	require.Len(t, imageEditRequests, 1)
	capturedEdit := <-imageEditRequests
	mediaType, mediaParameters, err := mime.ParseMediaType(capturedEdit.contentType)
	require.NoError(t, err)
	assert.Equal(t, "multipart/form-data", mediaType)
	multipartReader := multipart.NewReader(bytes.NewReader(capturedEdit.body), mediaParameters["boundary"])
	editForm, err := multipartReader.ReadForm(1024)
	require.NoError(t, err)
	defer editForm.RemoveAll()
	assert.Equal(t, []string{"image-main"}, editForm.Value["model"])
	assert.Equal(t, []string{"remove the background"}, editForm.Value["prompt"])
	assert.Equal(t, []string{"1024x1024"}, editForm.Value["size"])
	files := editForm.File["image"]
	require.Len(t, files, 1)
	imageFile, err := files[0].Open()
	require.NoError(t, err)
	imageBytes, err := io.ReadAll(imageFile)
	require.NoError(t, err)
	require.NoError(t, imageFile.Close())
	inlineImage := orchestrationAttachedImages(editInfo.Request.(*dto.GeneralOpenAIRequest).Messages)
	require.Len(t, inlineImage, 1)
	assert.Equal(t, inlineImage[0].Data, imageBytes)
	var editResponse dto.OpenAITextResponse
	require.NoError(t, common.Unmarshal(editRecorder.Body.Bytes(), &editResponse))
	assert.Contains(t, editResponse.Choices[0].Message.StringContent(), "https://media.example/edited.png")
	var userAfterEdit model.User
	require.NoError(t, db.First(&userAfterEdit, user.Id).Error)
	assert.Less(t, userAfterEdit.Quota, updatedUser.Quota, "the image edit call must follow the existing image billing path")

	t.Run("configured deadline cancels upstream and prevents tool charges", func(t *testing.T) {
		client := service.GetHttpClient()
		originalTransport := client.Transport
		t.Cleanup(func() { client.Transport = originalTransport })
		requests := 0
		client.Transport = orchestrationTransport(func(request *http.Request) (*http.Response, error) {
			requests++
			_, hasDeadline := request.Context().Deadline()
			if !assert.True(t, hasDeadline, "upstream receives the execution deadline") {
				return nil, context.DeadlineExceeded
			}
			<-request.Context().Done()
			return nil, request.Context().Err()
		})
		timeoutContext := c.Copy()
		timeoutContext.Writer = newCaptureWriter(httptest.NewRecorder())
		limits := orchestration.ExecutionLimits()
		limits.TimeoutSeconds = 1
		timeoutContext.Set("orchestration_limits", limits)
		timeoutContext.Set(common.RequestIdKey, common.NewRequestId())
		request := &dto.GeneralOpenAIRequest{Model: "creative-auto", Messages: []dto.Message{{Role: "user", Content: "draw a bird"}}}
		info, err := relaycommon.GenRelayInfo(timeoutContext, types.RelayFormatOpenAI, request, nil)
		require.NoError(t, err)
		info.BillingModelName = "text-main"
		require.Nil(t, PrepareRequestBilling(timeoutContext, info))
		callErr := TextHelper(timeoutContext, info)
		require.NotNil(t, callErr)
		assert.Equal(t, http.StatusRequestTimeout, callErr.StatusCode)
		RefundFailedRequestBilling(timeoutContext, info, callErr)
		refundContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, service.WaitBillingRefunds(refundContext))
		assert.Equal(t, 1, requests)
		assert.Empty(t, imageRequests)
		var afterTimeout model.User
		require.NoError(t, db.First(&afterTimeout, user.Id).Error)
		assert.Equal(t, userAfterEdit.Quota, afterTimeout.Quota)
	})

	t.Run("deleted configuration rejects further paid calls", func(t *testing.T) {
		require.NoError(t, model.DeleteModelOrchestration(orchestration.Id))
		response, callErr := executeOrchestrationImage(c, "image-main", dto.ImageRequest{Model: "image-main", Prompt: "draw another bird", N: common.GetPointer(uint(1))}, 1)
		assert.Nil(t, response)
		require.NotNil(t, callErr)
		assert.Equal(t, http.StatusForbidden, callErr.StatusCode)
		assert.Empty(t, imageRequests)
		var afterRejection model.User
		require.NoError(t, db.First(&afterRejection, user.Id).Error)
		assert.Equal(t, userAfterEdit.Quota, afterRejection.Quota)
	})
}
