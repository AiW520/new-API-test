package controller

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"gorm.io/gorm"
)

type orchestrationRequest struct {
	Version             *int64   `json:"version"`
	PublicModel         string   `json:"public_model"`
	PrimaryModel        string   `json:"primary_model"`
	Description         string   `json:"description"`
	Enabled             bool     `json:"enabled"`
	AllowedGroups       []string `json:"allowed_groups"`
	ImageModel          string   `json:"image_model"`
	ImageEnabled        bool     `json:"image_enabled"`
	ImageEditEnabled    bool     `json:"image_edit_enabled"`
	MaxToolRounds       *int     `json:"max_tool_rounds"`
	MaxToolCalls        *int     `json:"max_tool_calls"`
	MaxImages           *int     `json:"max_images"`
	TimeoutSeconds      *int     `json:"timeout_seconds"`
	ImageFallbackModels []string `json:"image_fallback_models"`
}

func writeOrchestrationError(c *gin.Context, status int, err error) {
	if errors.Is(err, model.ErrOrchestrationConflict) {
		common.ApiErrorStatus(c, http.StatusConflict, common.NewMessage("Orchestration configuration changed. Reload it before saving."))
		return
	}
	c.JSON(status, gin.H{"success": false, "message": err.Error()})
}

func orchestrationFromRequest(request orchestrationRequest) model.ModelOrchestration {
	return model.ModelOrchestration{
		PublicModel:         request.PublicModel,
		PrimaryModel:        request.PrimaryModel,
		Description:         request.Description,
		Enabled:             request.Enabled,
		ImageModel:          request.ImageModel,
		ImageEnabled:        request.ImageEnabled,
		ImageEditEnabled:    request.ImageEditEnabled,
		MaxToolRounds:       lo.FromPtr(request.MaxToolRounds),
		MaxToolCalls:        lo.FromPtr(request.MaxToolCalls),
		MaxImages:           lo.FromPtr(request.MaxImages),
		TimeoutSeconds:      lo.FromPtr(request.TimeoutSeconds),
		ImageFallbackModels: request.ImageFallbackModels,
	}
}

func ListModelOrchestrations(c *gin.Context) {
	rows, err := model.ListModelOrchestrations()
	if err != nil {
		writeOrchestrationError(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": rows})
}

func CreateModelOrchestration(c *gin.Context) {
	var request orchestrationRequest
	if err := common.DecodeJson(c.Request.Body, &request); err != nil {
		writeOrchestrationError(c, http.StatusBadRequest, errors.New("invalid orchestration request"))
		return
	}
	row := orchestrationFromRequest(request)
	if err := model.SaveModelOrchestration(&row, request.AllowedGroups); err != nil {
		writeOrchestrationError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": row.View()})
}

func UpdateModelOrchestration(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		writeOrchestrationError(c, http.StatusBadRequest, errors.New("invalid orchestration id"))
		return
	}
	row, err := model.GetModelOrchestration(id)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, gorm.ErrRecordNotFound) {
			status = http.StatusNotFound
		}
		writeOrchestrationError(c, status, err)
		return
	}
	var request orchestrationRequest
	if err := common.DecodeJson(c.Request.Body, &request); err != nil {
		writeOrchestrationError(c, http.StatusBadRequest, errors.New("invalid orchestration request"))
		return
	}
	updated := orchestrationFromRequest(request)
	if request.MaxToolRounds == nil {
		updated.MaxToolRounds = row.MaxToolRounds
	}
	if request.MaxToolCalls == nil {
		updated.MaxToolCalls = row.MaxToolCalls
	}
	if request.MaxImages == nil {
		updated.MaxImages = row.MaxImages
	}
	if request.TimeoutSeconds == nil {
		updated.TimeoutSeconds = row.TimeoutSeconds
	}
	updated.Id = row.Id
	// Legacy clients omit version. Preserve their update contract while still
	// detecting writes that race with this request's database read.
	updated.Version = row.Version
	if request.Version != nil {
		updated.Version = *request.Version
	}
	updated.CreatedTime = row.CreatedTime
	if err := model.SaveModelOrchestration(&updated, request.AllowedGroups); err != nil {
		writeOrchestrationError(c, http.StatusBadRequest, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": updated.View()})
}

func DeleteModelOrchestration(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		writeOrchestrationError(c, http.StatusBadRequest, errors.New("invalid orchestration id"))
		return
	}
	if err := model.DeleteModelOrchestration(id); err != nil {
		writeOrchestrationError(c, http.StatusInternalServerError, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}
