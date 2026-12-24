package relay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	hostdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
	"golang.org/x/image/webp"
)

const internalGenerateImageTool = "newapi_generate_image"

// IsOrchestrationRelayFormatSupported reports the only public protocol whose
// request and response loop currently executes orchestration tools.
func IsOrchestrationRelayFormatSupported(format types.RelayFormat) bool {
	return format == types.RelayFormatOpenAI
}

const (
	maxOrchestrationUsageTokens = int(^uint32(0) >> 1)
	maxOrchestrationEditImages  = 4
	maxOrchestrationEditBytes   = 20 << 20
)

type orchestrationImageArguments struct {
	Prompt string `json:"prompt"`
	Size   string `json:"size"`
	N      *uint  `json:"n,omitempty"`
}

type orchestrationEditArguments struct {
	Prompt     string `json:"prompt"`
	Size       string `json:"size"`
	ImageIndex *uint  `json:"image_index,omitempty"`
}

type orchestrationInputImage struct {
	Data      []byte
	MediaType string
	Extension string
	URL       string
}

func orchestrationTool() dto.ToolCallRequest {
	parameters, _ := common.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"prompt": map[string]any{"type": "string", "description": "Image generation prompt"},
			"size":   map[string]any{"type": "string", "description": "Optional image size"},
			"n":      map[string]any{"type": "integer", "minimum": 1, "maximum": dto.MaxImageN},
		},
		"required":             []string{"prompt"},
		"additionalProperties": false,
	})
	return dto.ToolCallRequest{
		Type: "function",
		Function: dto.FunctionRequest{
			Name:        internalGenerateImageTool,
			Description: "Generate an image using the administrator-approved image model.",
			Parameters:  parameters,
		},
	}
}

func orchestrationEditTool() dto.ToolCallRequest {
	parameters, _ := common.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"prompt":      map[string]any{"type": "string", "description": "How to edit the attached image"},
			"size":        map[string]any{"type": "string", "description": "Optional output image size"},
			"image_index": map[string]any{"type": "integer", "minimum": 0, "maximum": maxOrchestrationEditImages - 1},
		},
		"required":             []string{"prompt"},
		"additionalProperties": false,
	})
	return dto.ToolCallRequest{
		Type: "function",
		Function: dto.FunctionRequest{
			Name:        internalEditImageTool,
			Description: "Edit an image attached to the current user request using the administrator-approved image model.",
			Parameters:  parameters,
		},
	}
}

const internalEditImageTool = "newapi_edit_image"

func parseOrchestrationImageArguments(raw string) (orchestrationImageArguments, error) {
	var result orchestrationImageArguments
	var fields map[string]common.RawMessage
	if err := common.Unmarshal([]byte(raw), &fields); err != nil {
		return result, errors.New("invalid image tool arguments")
	}
	for field := range fields {
		if field != "prompt" && field != "size" && field != "n" {
			return result, fmt.Errorf("unsupported image tool argument %q", field)
		}
	}
	if err := common.Unmarshal([]byte(raw), &result); err != nil || strings.TrimSpace(result.Prompt) == "" {
		return result, errors.New("image tool prompt is required")
	}
	if result.N == nil {
		if _, present := fields["n"]; present {
			return result, errors.New("image tool n must be an integer")
		}
		result.N = common.GetPointer(uint(1))
	}
	if *result.N == 0 || *result.N > dto.MaxImageN {
		return result, fmt.Errorf("n must be between 1 and %d", dto.MaxImageN)
	}
	return result, nil
}

func parseOrchestrationEditArguments(raw string) (orchestrationEditArguments, error) {
	var result orchestrationEditArguments
	var fields map[string]common.RawMessage
	if err := common.Unmarshal([]byte(raw), &fields); err != nil {
		return result, errors.New("invalid image edit tool arguments")
	}
	for field := range fields {
		if field != "prompt" && field != "size" && field != "image_index" {
			return result, fmt.Errorf("unsupported image edit tool argument %q", field)
		}
	}
	if err := common.Unmarshal([]byte(raw), &result); err != nil || strings.TrimSpace(result.Prompt) == "" {
		return result, errors.New("image edit prompt is required")
	}
	if len(result.Prompt) > 8192 || len(result.Size) > 64 || strings.ContainsAny(result.Size, "\r\n") {
		return result, errors.New("image edit prompt or size exceeds supported bounds")
	}
	if imageIndex, present := fields["image_index"]; present && common.GetJsonType(imageIndex) == "null" {
		return result, errors.New("image_index must be an integer")
	}
	if result.ImageIndex == nil {
		result.ImageIndex = common.GetPointer(uint(0))
	}
	if *result.ImageIndex >= maxOrchestrationEditImages {
		return result, fmt.Errorf("image_index must be less than %d", maxOrchestrationEditImages)
	}
	return result, nil
}

func orchestrationAttachedImages(messages []dto.Message) []orchestrationInputImage {
	for index := len(messages) - 1; index >= 0; index-- {
		message := messages[index]
		if message.Role != "user" {
			continue
		}
		encoded, err := common.Marshal(message.Content)
		if err != nil || common.GetJsonType(encoded) != "array" {
			return nil
		}
		var parts []dto.MediaContent
		if common.Unmarshal(encoded, &parts) != nil {
			return nil
		}
		images := make([]orchestrationInputImage, 0, min(len(parts), maxOrchestrationEditImages))
		for _, part := range parts {
			if part.Type != dto.ContentTypeImageURL || len(images) == maxOrchestrationEditImages {
				continue
			}
			image := part.GetImageMedia()
			if image == nil {
				continue
			}
			parsed, ok := parseOrchestrationDataImage(image.Url)
			if ok {
				images = append(images, parsed)
				continue
			}
			if isOrchestrationRemoteImageURL(image.Url) {
				images = append(images, orchestrationInputImage{URL: strings.TrimSpace(image.Url)})
			}
		}
		return images
	}
	return nil
}

func isOrchestrationRemoteImageURL(raw string) bool {
	parsed, err := url.ParseRequestURI(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" || strings.Contains(raw, "#") || !safeOrchestrationImageURL(raw) {
		return false
	}
	return parsed.Port() == "" || parsed.Port() == "443"
}

func resolveOrchestrationInputImage(ctx context.Context, image orchestrationInputImage, fetch func(context.Context, string) ([]byte, error)) (orchestrationInputImage, error) {
	if image.URL == "" {
		return image, nil
	}
	data, err := fetch(ctx, image.URL)
	if err != nil {
		return orchestrationInputImage{}, err
	}
	parsed, ok := parseOrchestrationFetchedImage(data)
	if !ok {
		return orchestrationInputImage{}, errors.New("remote image must be a valid PNG, JPEG, or WebP image")
	}
	return parsed, nil
}

func parseOrchestrationFetchedImage(data []byte) (orchestrationInputImage, bool) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		config, err = webp.DecodeConfig(bytes.NewReader(data))
		format = "webp"
	}
	if err != nil || config.Width <= 0 || config.Height <= 0 || config.Width > 32768 || config.Height > 32768 || int64(config.Width)*int64(config.Height) > 100_000_000 {
		return orchestrationInputImage{}, false
	}
	var mediaType, extension string
	switch format {
	case "png":
		mediaType, extension = "image/png", ".png"
	case "jpeg":
		mediaType, extension = "image/jpeg", ".jpg"
	case "webp":
		mediaType, extension = "image/webp", ".webp"
	default:
		return orchestrationInputImage{}, false
	}
	return orchestrationInputImage{Data: data, MediaType: mediaType, Extension: extension}, true
}

func parseOrchestrationDataImage(raw string) (orchestrationInputImage, bool) {
	var image orchestrationInputImage
	if !strings.HasPrefix(raw, "data:") {
		return image, false
	}
	header, encoded, found := strings.Cut(strings.TrimSpace(raw), ",")
	if !found || !strings.HasSuffix(strings.ToLower(header), ";base64") {
		return image, false
	}
	mediaType := strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(header), "data:"), ";base64")
	mediaType = strings.ToLower(mediaType)
	switch mediaType {
	case "image/png", "image/jpeg", "image/webp":
	default:
		return image, false
	}
	if len(encoded) > base64.StdEncoding.EncodedLen(maxOrchestrationEditBytes) {
		return image, false
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(data) == 0 || len(data) > maxOrchestrationEditBytes {
		return image, false
	}
	parsed, ok := parseOrchestrationFetchedImage(data)
	if !ok || parsed.MediaType != mediaType {
		return image, false
	}
	return parsed, true
}

func addOrchestrationUsage(total, current *dto.Usage) error {
	if total == nil || current == nil {
		return errors.New("missing usage from primary model")
	}
	for _, count := range []int{current.PromptTokens, current.CompletionTokens, current.TotalTokens} {
		if count < 0 || count > maxOrchestrationUsageTokens {
			return errors.New("primary model returned usage outside supported bounds")
		}
	}
	if total.PromptTokens > maxOrchestrationUsageTokens-current.PromptTokens ||
		total.CompletionTokens > maxOrchestrationUsageTokens-current.CompletionTokens ||
		total.TotalTokens > maxOrchestrationUsageTokens-current.TotalTokens {
		return errors.New("orchestration usage exceeds supported bounds")
	}
	total.PromptTokens += current.PromptTokens
	total.CompletionTokens += current.CompletionTokens
	total.TotalTokens += current.TotalTokens
	return nil
}

func orchestrationImageURLs(response *dto.ImageResponse) []string {
	if response == nil {
		return nil
	}
	urls := make([]string, 0, len(response.Data))
	for _, item := range response.Data {
		if safeOrchestrationImageURL(item.Url) {
			urls = append(urls, strings.TrimSpace(item.Url))
		}
	}
	return urls
}

func runOrchestrationText(c *gin.Context, info *relaycommon.RelayInfo, request *dto.GeneralOpenAIRequest) (bool, *types.NewAPIError) {
	if c.GetBool("orchestration_internal") {
		return false, nil
	}
	imageModels := orchestrationImageModels(c)
	if !c.GetBool("orchestration_image_enabled") || len(imageModels) == 0 {
		return false, nil
	}
	if choice, ok := request.ToolChoice.(string); ok && choice == "none" {
		return false, nil
	}
	if len(request.Functions) > 0 || len(request.FunctionCall) > 0 {
		return false, nil
	}
	if request.ToolChoice != nil {
		if choice, ok := request.ToolChoice.(string); !ok || choice != "auto" {
			return false, nil
		}
	}
	for _, tool := range request.Tools {
		if tool.Function.Name == internalGenerateImageTool || tool.Function.Name == internalEditImageTool {
			return true, types.NewErrorWithStatusCode(errors.New("client tool name conflicts with a reserved orchestration tool"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
	}
	if request.N != nil && *request.N != 1 {
		return true, types.NewErrorWithStatusCode(errors.New("orchestration requires n to equal 1"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	// Keep a clean request snapshot on RelayInfo. TextHelper uses Request as
	// mutable adapter state, while retries must start from the client's request
	// without the server-injected tool or prior-round tool messages.
	limits := (model.ModelOrchestration{}).ExecutionLimits()
	if value, exists := c.Get("orchestration_limits"); exists {
		if snapshot, ok := value.(model.OrchestrationExecutionLimits); ok {
			limits = snapshot
		}
	}
	originalHTTP := c.Request
	executionContext, cancel := context.WithTimeout(originalHTTP.Context(), time.Duration(limits.TimeoutSeconds)*time.Second)
	defer cancel()
	c.Request = originalHTTP.WithContext(executionContext)
	defer func() { c.Request = originalHTTP }()
	originalRequest := info.Request
	defer func() { info.Request = originalRequest }()
	requestCopy, err := common.DeepCopy(request)
	if err != nil {
		return true, types.NewError(err, types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	request = requestCopy
	c.Set("orchestration_stream_response", request.Stream != nil && *request.Stream)
	c.Set("orchestration_stream_include_usage", request.StreamOptions != nil && request.StreamOptions.IncludeUsage)
	c.Set("orchestration_structured_response", request.ResponseFormat != nil && request.ResponseFormat.Type != "" && request.ResponseFormat.Type != "text")
	request.Stream = common.GetPointer(false)
	request.StreamOptions = nil
	c.Set("orchestration_handled", true)
	runID := c.GetString(common.RequestIdKey)
	if runID == "" {
		runID = common.NewRequestId()
	}
	c.Set("orchestration_run_id", runID)
	c.Set("orchestration_call_type", "run")
	attachedImages := orchestrationAttachedImages(request.Messages)
	clientToolCount := len(request.Tools)
	request.Tools = append(request.Tools, orchestrationTool())
	if len(attachedImages) > 0 && c.GetBool("orchestration_image_edit_enabled") {
		request.Tools = append(request.Tools, orchestrationEditTool())
	}
	clientToolNames := make(map[string]struct{}, clientToolCount)
	for _, tool := range request.Tools[:clientToolCount] {
		clientToolNames[tool.Function.Name] = struct{}{}
	}
	var response *dto.OpenAITextResponse
	var accumulatedUsage dto.Usage
	var generatedImageLinks []string
	toolCallCount := 0
	imageCount := 0
	usedToolCallIDs := make(map[string]struct{})
	for round := range limits.ToolRounds {
		c.Set("orchestration_round", round+1)
		if err := c.Request.Context().Err(); err != nil {
			return true, types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusRequestTimeout, types.ErrOptionWithSkipRetry())
		}
		var apiErr *types.NewAPIError
		response, apiErr = executeOrchestrationPrimary(c, info, request, round > 0)
		if err := executionContext.Err(); err != nil {
			return true, types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusRequestTimeout, types.ErrOptionWithSkipRetry())
		}
		if apiErr != nil {

			return true, apiErr
		}

		if err := addOrchestrationUsage(&accumulatedUsage, &response.Usage); err != nil {
			return true, types.NewErrorWithStatusCode(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		if len(response.Choices) != 1 || response.Choices[0].Message.Role != "assistant" {
			return true, types.NewErrorWithStatusCode(errors.New("primary model must return one assistant choice"), types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		message := response.Choices[0].Message
		var toolCalls []dto.ToolCallRequest
		if len(message.ToolCalls) > 0 {
			if err := common.Unmarshal(message.ToolCalls, &toolCalls); err != nil {
				return true, types.NewErrorWithStatusCode(errors.New("primary model returned malformed tool calls"), types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			}
		}
		if response.Choices[0].FinishReason != "tool_calls" && len(toolCalls) > 0 {
			return true, types.NewErrorWithStatusCode(errors.New("primary model returned tool calls without a tool_calls finish reason"), types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		if response.Choices[0].FinishReason == "tool_calls" && len(toolCalls) == 0 {
			return true, types.NewErrorWithStatusCode(errors.New("primary model returned an empty tool-call round"), types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		if len(toolCalls) == 0 {
			response.Usage = accumulatedUsage
			return true, writeOrchestrationResponse(c, response, &accumulatedUsage, generatedImageLinks)
		}
		request.Messages = append(request.Messages, message)
		type validatedOrchestrationCall struct {
			call   dto.ToolCallRequest
			image  orchestrationImageArguments
			edit   orchestrationEditArguments
			isEdit bool
		}
		validatedCalls := make([]validatedOrchestrationCall, 0, len(toolCalls))
		clientCalls := make([]dto.ToolCallRequest, 0, len(toolCalls))
		plannedImageCount := imageCount
		for _, call := range toolCalls {
			if call.Type != "function" || strings.TrimSpace(call.ID) == "" || strings.TrimSpace(call.Function.Name) == "" {
				return true, types.NewErrorWithStatusCode(errors.New("primary model returned a malformed tool call"), types.ErrorCodeInvalidRequest, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			}
			if _, duplicate := usedToolCallIDs[call.ID]; duplicate {
				return true, types.NewErrorWithStatusCode(errors.New("primary model returned a duplicate tool call id"), types.ErrorCodeInvalidRequest, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			}
			usedToolCallIDs[call.ID] = struct{}{}
			if call.Function.Name != internalGenerateImageTool && call.Function.Name != internalEditImageTool {
				if _, declared := clientToolNames[call.Function.Name]; !declared {
					return true, types.NewErrorWithStatusCode(errors.New("primary model returned an undeclared client tool call"), types.ErrorCodeInvalidRequest, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
				}
				clientCalls = append(clientCalls, call)
				continue
			}
			if call.Function.Name == internalEditImageTool {
				if !c.GetBool("orchestration_image_edit_enabled") {
					return true, types.NewErrorWithStatusCode(errors.New("image editing is not enabled for this orchestration"), types.ErrorCodeInvalidRequest, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
				}
				args, argsErr := parseOrchestrationEditArguments(call.Function.Arguments)
				if argsErr != nil {
					return true, types.NewErrorWithStatusCode(argsErr, types.ErrorCodeInvalidRequest, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
				}
				if int(*args.ImageIndex) >= len(attachedImages) {
					return true, types.NewErrorWithStatusCode(errors.New("image edit tool selected an unavailable attached image"), types.ErrorCodeInvalidRequest, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
				}
				plannedImageCount++
				if plannedImageCount > limits.Images {
					return true, types.NewErrorWithStatusCode(errors.New("orchestration image quantity limit reached"), types.ErrorCodeInvalidRequest, http.StatusTooManyRequests, types.ErrOptionWithSkipRetry())
				}
				validatedCalls = append(validatedCalls, validatedOrchestrationCall{call: call, edit: args, isEdit: true})
				continue
			}
			args, argsErr := parseOrchestrationImageArguments(call.Function.Arguments)
			if argsErr != nil {
				return true, types.NewErrorWithStatusCode(argsErr, types.ErrorCodeInvalidRequest, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			}
			plannedImageCount += int(*args.N)
			if plannedImageCount > limits.Images {
				return true, types.NewErrorWithStatusCode(errors.New("orchestration image quantity limit reached"), types.ErrorCodeInvalidRequest, http.StatusTooManyRequests, types.ErrOptionWithSkipRetry())
			}
			validatedCalls = append(validatedCalls, validatedOrchestrationCall{call: call, image: args})
		}
		if len(validatedCalls) == 0 {
			response.Usage = accumulatedUsage
			encodedCalls, err := common.Marshal(clientCalls)
			if err != nil {
				return true, types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
			}
			response.Choices[0].Message.ToolCalls = encodedCalls
			return true, writeOrchestrationResponse(c, response, &accumulatedUsage, generatedImageLinks)
		}
		if round == limits.ToolRounds-1 || toolCallCount+len(validatedCalls) > limits.ToolCalls {
			return true, types.NewErrorWithStatusCode(errors.New("orchestration tool-call limit reached"), types.ErrorCodeInvalidRequest, http.StatusTooManyRequests, types.ErrOptionWithSkipRetry())
		}
		for _, validated := range validatedCalls {
			if err := c.Request.Context().Err(); err != nil {
				return true, types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusRequestTimeout, types.ErrOptionWithSkipRetry())
			}
			var imageResponse *dto.ImageResponse
			var imageErr *types.NewAPIError
			if validated.isEdit {
				image, resolveErr := resolveOrchestrationInputImage(c.Request.Context(), attachedImages[*validated.edit.ImageIndex], service.FetchOrchestrationImageURL)
				if resolveErr != nil {
					return true, types.NewErrorWithStatusCode(resolveErr, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
				}
				imageResponse, imageErr = executeOrchestrationImageEditWithFallbacks(c, imageModels, validated.edit, image, limits.Images-imageCount)
			} else {
				imageResponse, imageErr = executeOrchestrationImageWithFallbacks(c, imageModels, validated.image, limits.Images-imageCount)
			}
			if err := executionContext.Err(); err != nil {
				return true, types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusRequestTimeout, types.ErrOptionWithSkipRetry())
			}
			if imageErr != nil {
				return true, imageErr
			}
			imageURLs := orchestrationImageURLs(imageResponse)
			toolResult, err := common.Marshal(map[string]any{"images": imageURLs})
			if err != nil {
				return true, types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
			}
			request.Messages = append(request.Messages, dto.Message{Role: "tool", ToolCallId: validated.call.ID, Content: string(toolResult)})
			for _, imageURL := range imageURLs {
				generatedImageLinks = append(generatedImageLinks, fmt.Sprintf("![Generated image](%s)", imageURL))
			}
			toolCallCount++
			imageCount += c.GetInt("orchestration_last_image_count")
		}
		if len(clientCalls) > 0 {
			response.Usage = accumulatedUsage
			encodedCalls, err := common.Marshal(clientCalls)
			if err != nil {
				return true, types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
			}
			response.Choices[0].Message.ToolCalls = encodedCalls
			response.Choices[0].FinishReason = "tool_calls"
			return true, writeOrchestrationResponse(c, response, &accumulatedUsage, generatedImageLinks)
		}
	}
	return true, types.NewErrorWithStatusCode(errors.New("orchestration did not produce a final response"), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
}

func orchestrationImageModels(c *gin.Context) []string {
	models := []string{strings.TrimSpace(c.GetString("orchestration_image_model"))}
	models = append(models, orchestrationFallbackSnapshot(c)...)
	result := make([]string, 0, len(models))
	for _, modelName := range models {
		if modelName != "" && !slices.Contains(result, modelName) {
			result = append(result, modelName)
		}
	}
	return result
}

func orchestrationFallbackSnapshot(c *gin.Context) []string {
	fallbacks, ok := c.Get("orchestration_image_fallback_models")
	if !ok {
		return nil
	}
	models, ok := fallbacks.([]string)
	if !ok {
		return nil
	}
	return append([]string(nil), models...)
}

func orchestrationImageMayFailover(apiErr *types.NewAPIError) bool {
	if apiErr == nil {
		return false
	}
	if apiErr.GetErrorCode() == types.ErrorCodeGetChannelFailed {
		// Channel selection failures happen before a provider receives the call.
		return apiErr.StatusCode >= http.StatusInternalServerError && apiErr.StatusCode < 600
	}
	if types.IsSkipRetryError(apiErr) {
		return false
	}
	if service.RelayErrorSource(apiErr) != "upstream" {
		return false
	}
	// Only explicit provider rejection statuses have a known unaccepted state.
	// Transport errors, gateway timeouts and malformed replies may have charged.
	return apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode == http.StatusServiceUnavailable
}

func executeOrchestrationImageWithFallbacks(parent *gin.Context, models []string, args orchestrationImageArguments, remainingImages int) (*dto.ImageResponse, *types.NewAPIError) {
	var lastError *types.NewAPIError
	for index, modelName := range models {
		request := dto.ImageRequest{Model: modelName, Prompt: args.Prompt, Size: args.Size, N: args.N}
		response, apiErr := executeOrchestrationImage(parent, modelName, request, remainingImages)
		if apiErr == nil {
			return response, nil
		}
		lastError = apiErr
		if index == len(models)-1 || !orchestrationImageMayFailover(apiErr) {
			return nil, apiErr
		}
	}
	return nil, lastError
}

func executeOrchestrationImageEditWithFallbacks(parent *gin.Context, models []string, args orchestrationEditArguments, image orchestrationInputImage, remainingImages int) (*dto.ImageResponse, *types.NewAPIError) {
	var lastError *types.NewAPIError
	for index, modelName := range models {
		request := dto.ImageRequest{Model: modelName, Prompt: args.Prompt, Size: args.Size, N: common.GetPointer(uint(1))}
		body, contentType, err := orchestrationImageEditBody(modelName, args, image)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
		}
		response, apiErr := executeOrchestrationImageBody(parent, modelName, "/v1/images/edits", body, contentType, request, remainingImages)
		if apiErr == nil {
			return response, nil
		}
		lastError = apiErr
		if index == len(models)-1 || !orchestrationImageMayFailover(apiErr) {
			return nil, apiErr
		}
	}
	return nil, lastError
}

func orchestrationImageEditBody(modelName string, args orchestrationEditArguments, image orchestrationInputImage) ([]byte, string, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, field := range []struct{ name, value string }{{"model", modelName}, {"prompt", args.Prompt}, {"n", "1"}} {
		if err := writer.WriteField(field.name, field.value); err != nil {
			return nil, "", err
		}
	}
	if args.Size != "" {
		if err := writer.WriteField("size", args.Size); err != nil {
			return nil, "", err
		}
	}
	fileHeader := make(textproto.MIMEHeader)
	fileHeader.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "image", "filename": "input" + image.Extension}))
	fileHeader.Set("Content-Type", image.MediaType)
	part, err := writer.CreatePart(fileHeader)
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(image.Data); err != nil {
		return nil, "", err
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return body.Bytes(), writer.FormDataContentType(), nil
}

// A paid continuation must observe administrative revocations even when this
// node's channel cache has not synchronized yet. Keep cache-only disable state
// as well, and deliberately read persisted authorization at this boundary.
func orchestrationChannelAuthorized(c *gin.Context, channel *model.Channel, modelName, group string) bool {
	if channel == nil || channel.Status != common.ChannelStatusEnabled {
		return false
	}
	current, err := model.GetChannelById(channel.Id, false)
	if err != nil || current == nil || current.Status != common.ChannelStatusEnabled {
		return false
	}
	constraints := service.GetChannelConstraints(c)
	for _, candidate := range []*model.Channel{channel, current} {
		if matches, _ := model.ChannelSatisfiesFilters(candidate, modelName, constraints.Filters); !matches {
			return false
		}
	}
	if current.ChannelInfo.IsMultiKey {
		index := common.GetContextKeyInt(c, constant.ContextKeyChannelMultiKeyIndex)
		if status, exists := current.ChannelInfo.MultiKeyStatusList[index]; exists && status != common.ChannelStatusEnabled {
			return false
		}
	}
	if _, pinned, _ := constraints.ResolvedPin(); !pinned {
		models := current.GetModels()
		if !slices.Contains(current.GetGroups(), group) ||
			(!slices.Contains(models, modelName) && !slices.Contains(models, ratio_setting.RoutingMatchModelName(modelName))) ||
			!model.IsChannelEnabledForGroupModel(group, modelName, channel.Id) {
			return false
		}
	}
	return true
}

func executeOrchestrationPrimary(c *gin.Context, info *relaycommon.RelayInfo, request *dto.GeneralOpenAIRequest, chargeNewRequest bool) (*dto.OpenAITextResponse, *types.NewAPIError) {
	current, apiErr := authorizedOrchestrationConfig(c)
	if apiErr != nil {
		return nil, apiErr
	}
	if current.PrimaryModel != c.GetString("orchestration_primary_model") {
		return nil, types.NewErrorWithStatusCode(errors.New("orchestration primary delegation is no longer authorized"), types.ErrorCodeInvalidRequest, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	channel, err := model.CacheGetChannel(common.GetContextKeyInt(c, constant.ContextKeyChannelId))
	if err != nil {
		return nil, types.NewErrorWithStatusCode(err, types.ErrorCodeGetChannelFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	if !orchestrationChannelAuthorized(c, channel, current.PrimaryModel, info.UsingGroup) {
		return nil, types.NewErrorWithStatusCode(errors.New(i18n.T(c, i18n.MsgDistributorChannelDisabled)), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled || info.ChannelSetting.PassThroughBodyEnabled {
		return nil, types.NewErrorWithStatusCode(errors.New("orchestration does not support passthrough channels"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	requestBody, err := common.Marshal(request)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
	}
	capture, closeBody, apiErr := orchestrationCallContext(c, http.MethodPost, c.Request.URL.Path, requestBody)
	if apiErr != nil {
		return nil, apiErr
	}
	defer closeBody()
	recorder := httptest.NewRecorder()
	capture.Writer = newCaptureWriter(recorder)
	capture.Set("orchestration_internal", true)
	capture.Set("orchestration_call_type", "primary")
	primaryInfo := info
	if chargeNewRequest {
		// A new round is a new paid upstream request. Build fresh billing and
		// conversion state so subscription deltas and reservations cannot leak
		// from the already-settled first call.
		capture.Set(common.RequestIdKey, common.NewRequestId())
		common.SetContextKey(capture, constant.ContextKeyRequestStartTime, time.Now())
		var err error
		primaryInfo, err = relaycommon.GenRelayInfo(capture, types.RelayFormatOpenAI, request, nil)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeGenRelayInfoFailed, types.ErrOptionWithSkipRetry())
		}
		primaryInfo.BillingModelName = info.GetBillingModelName()
		primaryInfo.ForcePreConsume = true
		if apiErr := PrepareRequestBilling(capture, primaryInfo); apiErr != nil {
			return nil, RefundFailedRequestBilling(capture, primaryInfo, apiErr)
		}
	}
	primaryInfo.Request = request
	originalStream := primaryInfo.IsStream
	primaryInfo.IsStream = false
	defer func() { primaryInfo.IsStream = originalStream }()
	if apiErr := TextHelper(capture, primaryInfo); apiErr != nil {
		if chargeNewRequest {
			apiErr = RefundFailedRequestBilling(capture, primaryInfo, apiErr)
		}
		return nil, apiErr
	}
	// Success has already been settled, including when decoding the captured
	// response fails below. The outer controller must never replay this run
	// or refund an earlier completed call because a later call failed.
	c.Set("orchestration_charge_committed", true)
	var response dto.OpenAITextResponse
	if err := common.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		apiErr := types.NewErrorWithStatusCode(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		if chargeNewRequest {
			apiErr = RefundFailedRequestBilling(capture, primaryInfo, apiErr)
		}
		return nil, apiErr
	}
	return &response, nil
}

func executeOrchestrationImage(parent *gin.Context, modelName string, request dto.ImageRequest, remainingImages int) (*dto.ImageResponse, *types.NewAPIError) {
	body, err := common.Marshal(request)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
	}
	return executeOrchestrationImageBody(parent, modelName, "/v1/images/generations", body, "application/json", request, remainingImages)
}

// Re-read authorization before every paid call while retaining the original
// execution snapshot. Cosmetic changes do not restart a running request.
func authorizedOrchestrationConfig(parent *gin.Context) (*model.ModelOrchestration, *types.NewAPIError) {
	orchestrationID := parent.GetInt("orchestration_id")
	current, err := model.GetModelOrchestration(orchestrationID)
	if err != nil || current == nil || !current.Enabled || current.PublicModel != parent.GetString("orchestration_public_model") {
		return nil, types.NewErrorWithStatusCode(errors.New("orchestration delegation is no longer authorized"), types.ErrorCodeInvalidRequest, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	// Each child operation acts for the original user. Read current security
	// state directly so a cached token or an earlier round cannot retain
	// revoked permissions. Billing continues to use the existing reservation
	// and settlement services, including their atomic quota protection.
	if parent.Request.URL.Path == "/pg/chat/completions" {
		return authorizedPlaygroundOrchestrationConfig(parent, current)
	}
	user, err := model.GetUserById(common.GetContextKeyInt(parent, constant.ContextKeyUserId), false)
	if err != nil || user.Status != common.UserStatusEnabled {
		return nil, types.NewErrorWithStatusCode(errors.New(common.TranslateMessage(parent, i18n.MsgAuthUserBanned)), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	token, err := model.GetTokenByIds(common.GetContextKeyInt(parent, constant.ContextKeyTokenId), user.Id)
	if err != nil || token.Status != common.TokenStatusEnabled ||
		(token.ExpiredTime != -1 && token.ExpiredTime < common.GetTimestamp()) ||
		token.Key != common.GetContextKeyString(parent, constant.ContextKeyTokenKey) ||
		token.UnlimitedQuota != common.GetContextKeyBool(parent, constant.ContextKeyTokenUnlimited) {
		return nil, types.NewErrorWithStatusCode(errors.New(common.TranslateMessage(parent, i18n.MsgTokenInvalid)), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	if token.ModelLimitsEnabled && !middleware.TokenModelLimitAllows(token.GetModelLimitsMap(), current.PublicModel) {
		return nil, types.NewErrorWithStatusCode(errors.New(i18n.T(parent, i18n.MsgDistributorTokenModelForbidden, map[string]any{"Model": current.PublicModel})), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	if ips := token.GetIpLimits(); len(ips) > 0 && !common.IsIpInCIDRList(net.ParseIP(parent.ClientIP()), ips) {
		return nil, types.NewErrorWithStatusCode(errors.New(i18n.T(parent, i18n.MsgAuthTokenIPNotAllowed)), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	// A changed group needs a fresh external request and routing decision.
	// Never move an in-flight call to a new billing or authorization group.
	if user.Group != common.GetContextKeyString(parent, constant.ContextKeyUserGroup) ||
		token.Group != common.GetContextKeyString(parent, constant.ContextKeyTokenGroup) {
		return nil, types.NewErrorWithStatusCode(errors.New("orchestration delegation is no longer authorized"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	var autoGroups []string
	if token.Group == "auto" {
		groups, err := token.GetAutoGroups()
		value, exists := parent.Get("orchestration_token_auto_groups")
		snapshot, valid := value.([]string)
		if err != nil || !exists || !valid || !slices.Equal(groups, snapshot) {
			return nil, types.NewErrorWithStatusCode(errors.New("orchestration delegation is no longer authorized"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
		}
		autoGroups = service.GetUserAutoGroup(user.Group)
		if len(groups) > 0 {
			autoGroups = service.FilterUserTokenAutoGroups(user.Group, groups)
		}
	}
	if !refreshOrchestrationGroupAuthorization(parent, current, user.Group, autoGroups) {
		return nil, types.NewErrorWithStatusCode(errors.New("orchestration delegation is no longer authorized"), types.ErrorCodeInvalidRequest, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	return current, nil
}

func authorizedPlaygroundOrchestrationConfig(parent *gin.Context, current *model.ModelOrchestration) (*model.ModelOrchestration, *types.NewAPIError) {
	identity, ok := middleware.GetSessionAuthIdentity(parent)
	if !ok || identity.UserID != common.GetContextKeyInt(parent, constant.ContextKeyUserId) {
		return nil, types.NewErrorWithStatusCode(errors.New("orchestration requires a live dashboard session"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	_, user, err := service.ValidateLoginSession(identity)
	if err != nil || user == nil {
		return nil, types.NewErrorWithStatusCode(errors.New("orchestration requires a live dashboard session"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	if user.Group != common.GetContextKeyString(parent, constant.ContextKeyUserGroup) ||
		!refreshOrchestrationGroupAuthorization(parent, current, user.Group, service.GetUserAutoGroup(user.Group)) {
		return nil, types.NewErrorWithStatusCode(errors.New("orchestration delegation is no longer authorized"), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	return current, nil
}

// Intersect current permissions with the running routing snapshot. A later
// grant cannot broaden this run, while revocations also constrain child routes.
func refreshOrchestrationGroupAuthorization(parent *gin.Context, current *model.ModelOrchestration, userGroup string, autoGroups []string) bool {
	group := common.GetContextKeyString(parent, constant.ContextKeyUsingGroup)
	if group != "auto" {
		return current.AllowsGroup(group) && service.IsUserSelectableGroup(userGroup, group)
	}
	snapshot, ok := common.GetContextKeyType[[]string](parent, constant.ContextKeyTokenAutoGroups)
	if !ok || !service.GroupInUserUsableGroups(userGroup, "auto") {
		return false
	}
	allowed := make([]string, 0, len(snapshot))
	for _, candidate := range snapshot {
		if slices.Contains(autoGroups, candidate) && current.AllowsGroup(candidate) {
			allowed = append(allowed, candidate)
		}
	}
	common.SetContextKey(parent, constant.ContextKeyTokenAutoGroups, allowed)
	// The selected primary group also determines its billing context. Stop if
	// it was revoked rather than reusing a stale selection in another group.
	selected := common.GetContextKeyString(parent, constant.ContextKeyAutoGroup)
	return len(allowed) > 0 && (selected == "" || slices.Contains(allowed, selected))
}

func executeOrchestrationImageBody(parent *gin.Context, modelName, path string, body []byte, contentType string, request dto.ImageRequest, remainingImages int) (*dto.ImageResponse, *types.NewAPIError) {
	current, apiErr := authorizedOrchestrationConfig(parent)
	if apiErr != nil {
		return nil, apiErr
	}
	delegatedModels := append([]string{current.ImageModel}, current.ImageFallbacks()...)
	if !current.ImageEnabled || !slices.Contains(delegatedModels, modelName) || (path == "/v1/images/edits" && !current.ImageEditEnabled) {
		return nil, types.NewErrorWithStatusCode(errors.New("orchestration image delegation is no longer authorized"), types.ErrorCodeInvalidRequest, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	capture, closeBody, apiErr := orchestrationCallContextWithContentType(parent, http.MethodPost, path, body, contentType)
	if apiErr != nil {
		return nil, apiErr
	}
	defer closeBody()
	recorder := httptest.NewRecorder()
	capture.Writer = newCaptureWriter(recorder)
	capture.Set("orchestration_require_accessible_image_url", true)
	capture.Set("orchestration_internal", true)
	capture.Set("orchestration_call_type", "image_generation")
	if path == "/v1/images/edits" {
		capture.Set("orchestration_call_type", "image_edit")
	}
	capture.Set("orchestration_remaining_images", remainingImages)
	// Each capability call has its own billing idempotency key. Reusing the
	// chat request ID here could collide with the already-settled primary call.
	capture.Set(common.RequestIdKey, common.NewRequestId())
	channel, selectedGroup, selectErr := service.SelectChannelForRequest(capture, modelName, &service.RetryParam{Ctx: capture, ModelName: modelName, TokenGroup: common.GetContextKeyString(capture, constant.ContextKeyUsingGroup), RequestPath: path, Retry: common.GetPointer(0)})
	if selectErr != nil {
		message := selectErr.Message
		if message == "" {
			message = "no eligible image model channel"
		}
		return nil, types.NewErrorWithStatusCode(errors.New(message), types.ErrorCodeGetChannelFailed, selectErr.StatusCode, types.ErrOptionWithSkipRetry())
	}
	if apiErr := middleware.SetupContextForSelectedChannel(capture, channel, modelName); apiErr != nil {
		return nil, apiErr
	}
	if selectedGroup == "" {
		selectedGroup = common.GetContextKeyString(capture, constant.ContextKeyUsingGroup)
	}
	if !orchestrationChannelAuthorized(capture, channel, modelName, selectedGroup) {
		return nil, types.NewErrorWithStatusCode(errors.New(i18n.T(capture, i18n.MsgDistributorChannelDisabled)), types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}
	common.SetContextKey(capture, constant.ContextKeyOriginalModel, modelName)
	capture.Set("model_mapping", common.GetContextKeyString(capture, constant.ContextKeyChannelModelMapping))
	info, err := relaycommon.GenRelayInfo(capture, types.RelayFormatOpenAIImage, &request, nil)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeGenRelayInfoFailed)
	}
	// The parent request keeps the public alias for routing. The nested image
	// call is billed and audited under its selected capability model.
	info.OriginModelName = modelName
	info.BillingModelName = modelName
	info.ForcePreConsume = true
	// The child uses the image API path internally, but a playground request
	// still bills the authenticated dashboard user's wallet without a token.
	info.IsPlayground = parent.Request.URL.Path == "/pg/chat/completions"
	apiErr = PrepareRequestBilling(capture, info)
	if apiErr != nil {
		return nil, RefundFailedRequestBilling(capture, info, apiErr)
	}
	apiErr = ImageHelper(capture, info)
	apiErr = RefundFailedRequestBilling(capture, info, apiErr)
	if apiErr != nil {
		return nil, apiErr
	}
	response, err := decodeOrchestrationImageResponse(recorder.Body.Bytes())
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody, types.ErrOptionWithSkipRetry())
	}
	parent.Set("orchestration_last_image_count", max(info.RequestedImageCount(), len(orchestrationImageURLs(response))))
	return response, nil
}

func decodeOrchestrationImageResponse(body []byte) (*dto.ImageResponse, error) {
	var envelope struct {
		Data     common.RawMessage `json:"data"`
		Created  int64             `json:"created"`
		Metadata common.RawMessage `json:"metadata,omitempty"`
	}
	if err := common.Unmarshal(body, &envelope); err != nil {
		return nil, err
	}
	response := &dto.ImageResponse{Created: envelope.Created, Metadata: envelope.Metadata}
	switch common.GetJsonType(envelope.Data) {
	case "array":
		if err := common.Unmarshal(envelope.Data, &response.Data); err != nil {
			return nil, err
		}
	case "object":
		var item dto.ImageData
		if err := common.Unmarshal(envelope.Data, &item); err != nil {
			return nil, err
		}
		response.Data = []dto.ImageData{item}
	default:
		return nil, errors.New("image provider returned an invalid data payload")
	}
	if !orchestrationImageResponseHasSafeURLs(response) {
		return nil, errors.New("image provider returned no safe accessible URL")
	}
	return response, nil
}

func orchestrationImageResponseHasSafeURLs(response *dto.ImageResponse) bool {
	if response == nil {
		return false
	}
	found := false
	for _, item := range response.Data {
		if strings.TrimSpace(item.Url) == "" && strings.TrimSpace(item.B64Json) == "" {
			continue
		}
		if !safeOrchestrationImageURL(item.Url) {
			return false
		}
		found = true
	}
	return found
}

// orchestrationCallContext gives each internal call its own replayable body
// and updates the request-path filter used by channel selection. Gin's Copy
// shares pointer-valued context entries, so BodyStorage and routing filters
// must be replaced before the child relay starts.
func orchestrationCallContext(parent *gin.Context, method, path string, body []byte) (*gin.Context, func(), *types.NewAPIError) {
	return orchestrationCallContextWithContentType(parent, method, path, body, "application/json")
}

func orchestrationCallContextWithContentType(parent *gin.Context, method, path string, body []byte, contentType string) (*gin.Context, func(), *types.NewAPIError) {
	storage, err := common.CreateBodyStorage(body)
	if err != nil {
		return nil, nil, types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	capture := parent.Copy()
	capture.Request = capture.Request.Clone(capture.Request.Context())
	capture.Request.Method = method
	capture.Request.URL.Path = path
	capture.Request.Header = capture.Request.Header.Clone()
	capture.Request.Header.Set("Content-Type", contentType)
	capture.Request.ContentLength = int64(len(body))
	capture.Request.GetBody = func() (io.ReadCloser, error) {
		reader, readerErr := storage.NewReader()
		return reader, readerErr
	}
	capture.Request.Body = io.NopCloser(common.NewReplayableBodyReader(storage))
	capture.Set(common.KeyBodyStorage, storage)
	if constraints, ok := common.GetContextKeyType[*hostdto.ChannelConstraints](capture, constant.ContextKeyChannelConstraints); ok && constraints != nil {
		isolated := *constraints
		isolated.Pins = append([]hostdto.ChannelPin(nil), constraints.Pins...)
		isolated.Filters = append([]hostdto.ChannelFilter(nil), constraints.Filters...)
		for index := range isolated.Filters {
			filter := &isolated.Filters[index]
			if filter.RequestPath != "" {
				filter.RequestPath = common.NormalizeRelayPath(path)
			}
		}
		common.SetContextKey(capture, constant.ContextKeyChannelConstraints, &isolated)
	}
	return capture, func() { _ = storage.Close() }, nil
}

func writeOrchestrationResponse(c *gin.Context, response *dto.OpenAITextResponse, usage *dto.Usage, mediaLinks []string) *types.NewAPIError {
	response.Usage = *usage
	// Structured output belongs to the requested JSON format or schema. Adding
	// prose or fields here would invalidate an otherwise valid upstream result.
	if c.GetBool("orchestration_structured_response") {
		mediaLinks = nil
	}
	// Preserve generated links in free-form responses and client-tool handoffs.
	// Keep non-text content intact when an upstream uses content parts.
	message := &response.Choices[0].Message
	var missingLinks []string
	content := message.StringContent()
	for _, link := range mediaLinks {
		openParen := strings.IndexByte(link, '(')
		closeParen := strings.LastIndexByte(link, ')')
		if openParen < 0 || closeParen <= openParen || !strings.Contains(content, "("+link[openParen+1:closeParen]+")") {
			missingLinks = append(missingLinks, link)
		}
	}
	if len(missingLinks) > 0 {
		links := strings.Join(missingLinks, "\n\n")
		switch value := message.Content.(type) {
		case nil:
			message.SetStringContent(links)
		case string:
			if value != "" {
				value += "\n\n"
			}
			message.SetStringContent(value + links)
		case []any:
			message.Content = append(value, map[string]any{"type": "text", "text": links})
		default:
			return types.NewErrorWithStatusCode(errors.New("unsupported assistant content for generated artifacts"), types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
	}
	response.Model = c.GetString("orchestration_public_model")
	if c.GetBool("orchestration_stream_response") {
		// Buffer every internal round, then emit a single Chat Completions
		// stream. No internal tool name or intermediate success reaches the
		// client, and all errors before final output retain their HTTP status.
		choice := response.Choices[0]
		delta := map[string]any{"role": "assistant", "content": choice.Message.Content}
		if len(choice.Message.ToolCalls) > 0 {
			var toolCalls []dto.ToolCallRequest
			if err := common.Unmarshal(choice.Message.ToolCalls, &toolCalls); err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody, types.ErrOptionWithSkipRetry())
			}
			streamToolCalls := make([]map[string]any, 0, len(toolCalls))
			for index, call := range toolCalls {
				streamToolCalls = append(streamToolCalls, map[string]any{
					"index": index,
					"id":    call.ID,
					"type":  call.Type,
					"function": map[string]any{
						"name":      call.Function.Name,
						"arguments": call.Function.Arguments,
					},
				})
			}
			delta["tool_calls"] = streamToolCalls
		}
		if choice.Message.ReasoningContent != nil {
			delta["reasoning_content"] = choice.Message.ReasoningContent
		}
		if choice.Message.Reasoning != nil {
			delta["reasoning"] = choice.Message.Reasoning
		}
		if len(choice.Message.Annotations) > 0 {
			delta["annotations"] = choice.Message.Annotations
		}
		chunks := []map[string]any{
			{"id": response.Id, "object": "chat.completion.chunk", "created": response.Created, "model": response.Model, "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}}},
			{"id": response.Id, "object": "chat.completion.chunk", "created": response.Created, "model": response.Model, "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": choice.FinishReason}}},
		}
		if c.GetBool("orchestration_stream_include_usage") {
			chunks = append(chunks, map[string]any{"id": response.Id, "object": "chat.completion.chunk", "created": response.Created, "model": response.Model, "choices": []any{}, "usage": response.Usage})
		}
		helper.SetEventStreamHeaders(c)
		for _, chunk := range chunks {
			if err := helper.ObjectData(c, chunk); err != nil {
				return types.NewError(err, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			}
		}
		helper.Done(c)
		return nil
	}
	data, err := common.Marshal(response)
	if err != nil {
		return types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", data)
	return nil
}

func imageMarkdownLinks(response *dto.ImageResponse) string {
	var links []string
	for _, item := range response.Data {
		url := strings.TrimSpace(item.Url)
		if safeOrchestrationImageURL(url) {
			links = append(links, fmt.Sprintf("![Generated image](%s)", url))
		}
	}
	return strings.Join(links, "\n\n")
}

func safeOrchestrationImageURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" || parsed.User != nil {
		return false
	}
	hostname := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if hostname == "localhost" || strings.HasSuffix(hostname, ".localhost") || strings.HasSuffix(hostname, ".local") {
		return false
	}
	if address := net.ParseIP(hostname); address != nil {
		protection := common.SSRFProtection{}
		if !protection.IsIPAccessAllowed(address) {
			return false
		}
	}
	for _, character := range raw {
		if character < 0x20 || strings.ContainsRune("<>()[\\]", character) {
			return false
		}
	}
	return true
}

type captureWriter struct {
	recorder *httptest.ResponseRecorder
}

func newCaptureWriter(recorder *httptest.ResponseRecorder) gin.ResponseWriter {
	return &captureWriter{recorder: recorder}
}

func (w *captureWriter) Write(data []byte) (int, error) {
	return w.recorder.Write(data)
}

func (w *captureWriter) WriteHeader(code int) {
	w.recorder.WriteHeader(code)
}

func (w *captureWriter) WriteHeaderNow() {
	w.recorder.WriteHeader(w.Status())
}

func (w *captureWriter) WriteString(value string) (int, error) {
	return w.Write([]byte(value))
}

func (w *captureWriter) Header() http.Header {
	return w.recorder.Header()
}

func (w *captureWriter) Status() int   { return w.recorder.Code }
func (w *captureWriter) Written() bool { return w.recorder.Code != 0 }
func (w *captureWriter) Size() int     { return w.recorder.Body.Len() }
func (w *captureWriter) ResponseBody() []byte {
	return w.recorder.Body.Bytes()
}

func (w *captureWriter) Flush() {
	w.recorder.Flush()
}

func (w *captureWriter) CloseNotify() <-chan bool {
	return make(chan bool)
}

func (w *captureWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, http.ErrNotSupported
}

func (w *captureWriter) Pusher() http.Pusher {
	return nil
}
