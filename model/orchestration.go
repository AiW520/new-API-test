package model

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const maxOrchestrationImageFallbacks = 16

var ErrOrchestrationConflict = errors.New("Orchestration configuration changed. Reload it before saving.")

// ModelOrchestration is a virtual public model backed by an existing text
// model and optional capability models. A disabled row has no routing effect.
type ModelOrchestration struct {
	Id                  int      `json:"id"`
	Version             int64    `json:"version" gorm:"not null;default:1"`
	PublicModel         string   `json:"public_model" gorm:"size:128;not null;uniqueIndex"`
	PrimaryModel        string   `json:"primary_model" gorm:"size:128;not null"`
	Description         string   `json:"description,omitempty" gorm:"type:text"`
	Enabled             bool     `json:"enabled"`
	AllowedGroups       string   `json:"-" gorm:"type:text"`
	ImageModel          string   `json:"image_model,omitempty" gorm:"size:128"`
	ImageFallbacksJSON  string   `json:"-" gorm:"type:text"`
	ImageFallbackModels []string `json:"-" gorm:"-"`
	ImageEnabled        bool     `json:"image_enabled"`
	ImageEditEnabled    bool     `json:"image_edit_enabled"`
	MaxToolRounds       int      `json:"max_tool_rounds"`
	MaxToolCalls        int      `json:"max_tool_calls"`
	MaxImages           int      `json:"max_images"`
	TimeoutSeconds      int      `json:"timeout_seconds"`
	CreatedTime         int64    `json:"created_time" gorm:"bigint;not null"`
	UpdatedTime         int64    `json:"updated_time" gorm:"bigint;not null"`
}

type OrchestrationExecutionLimits struct {
	ToolRounds     int
	ToolCalls      int
	Images         int
	TimeoutSeconds int
}

// ExecutionLimits also bounds snapshots read from older or manually edited rows.
// Zero values retain the defaults used before execution limits were configurable.
func (o ModelOrchestration) ExecutionLimits() OrchestrationExecutionLimits {
	limits := OrchestrationExecutionLimits{o.MaxToolRounds, o.MaxToolCalls, o.MaxImages, o.TimeoutSeconds}
	for _, field := range []struct {
		value             *int
		fallback, maximum int
	}{
		{&limits.ToolRounds, 4, 16}, {&limits.ToolCalls, 8, 32},
		{&limits.Images, 8, 32}, {&limits.TimeoutSeconds, 300, 600},
	} {
		if *field.value <= 0 {
			*field.value = field.fallback
		}
		*field.value = min(*field.value, field.maximum)
	}
	return limits
}

func migrateModelOrchestrationLimits() error {
	for field, value := range map[string]int{"max_tool_rounds": 4, "max_tool_calls": 8, "max_images": 8, "timeout_seconds": 300, "version": 1} {
		if err := DB.Model(&ModelOrchestration{}).Where(field+" IS NULL OR "+field+" = ?", 0).Update(field, value).Error; err != nil {
			return err
		}
	}
	return nil
}

// ModelOrchestrationView is the API representation with decoded group names.
type ModelOrchestrationView struct {
	ModelOrchestration
	AllowedGroups       []string `json:"allowed_groups,omitempty"`
	ImageFallbackModels []string `json:"image_fallback_models,omitempty"`
}

func (o ModelOrchestration) View() ModelOrchestrationView {
	return ModelOrchestrationView{ModelOrchestration: o, AllowedGroups: o.Groups(), ImageFallbackModels: o.ImageFallbacks()}
}

func (o ModelOrchestration) ImageFallbacks() []string {
	if o.ImageFallbackModels != nil {
		return o.ImageFallbackModels
	}
	if strings.TrimSpace(o.ImageFallbacksJSON) == "" {
		return nil
	}
	var models []string
	if err := common.UnmarshalJsonStr(o.ImageFallbacksJSON, &models); err != nil {
		return nil
	}
	return models
}

func (o ModelOrchestration) Groups() []string {
	if strings.TrimSpace(o.AllowedGroups) == "" {
		return nil
	}
	var groups []string
	if err := common.UnmarshalJsonStr(o.AllowedGroups, &groups); err != nil {
		return nil
	}
	return groups
}

func (o *ModelOrchestration) SetGroups(groups []string) error {
	clean := make([]string, 0, len(groups))
	for _, group := range groups {
		group = strings.TrimSpace(group)
		if group != "" && !slices.Contains(clean, group) {
			clean = append(clean, group)
		}
	}
	if len(clean) == 0 {
		o.AllowedGroups = "[]"
		return nil
	}
	data, err := common.Marshal(clean)
	if err != nil {
		return err
	}
	o.AllowedGroups = string(data)
	return nil
}

func (o ModelOrchestration) AllowsGroup(group string) bool {
	groups := o.Groups()
	return len(groups) > 0 && slices.Contains(groups, group)
}

func validateOrchestration(o *ModelOrchestration) error {
	for _, field := range []struct {
		name              string
		value             *int
		fallback, maximum int
	}{
		{"max_tool_rounds", &o.MaxToolRounds, 4, 16}, {"max_tool_calls", &o.MaxToolCalls, 8, 32},
		{"max_images", &o.MaxImages, 8, 32}, {"timeout_seconds", &o.TimeoutSeconds, 300, 600},
	} {
		if *field.value < 0 || *field.value > field.maximum {
			return fmt.Errorf("%s must be between 1 and %d, or 0 for the default", field.name, field.maximum)
		}
		if *field.value == 0 {
			*field.value = field.fallback
		}
	}
	o.PublicModel = strings.TrimSpace(o.PublicModel)
	o.PrimaryModel = strings.TrimSpace(o.PrimaryModel)
	o.ImageModel = strings.TrimSpace(o.ImageModel)
	fallbackModels := make([]string, 0)
	for _, name := range o.ImageFallbacks() {
		name = strings.TrimSpace(name)
		if len(name) > 128 {
			return errors.New("image fallback model names must be at most 128 bytes")
		}
		if name != "" && name != o.ImageModel && !slices.Contains(fallbackModels, name) {
			fallbackModels = append(fallbackModels, name)
		}
	}
	if len(fallbackModels) > maxOrchestrationImageFallbacks {
		return fmt.Errorf("image fallback models cannot exceed %d entries", maxOrchestrationImageFallbacks)
	}
	if len(fallbackModels) > 0 {
		data, err := common.Marshal(fallbackModels)
		if err != nil {
			return err
		}
		o.ImageFallbackModels = fallbackModels
		o.ImageFallbacksJSON = string(data)
	} else {
		o.ImageFallbackModels = []string{}
		o.ImageFallbacksJSON = "[]"
	}
	if o.PublicModel == "" || o.PrimaryModel == "" {
		return errors.New("public_model and primary_model are required")
	}
	if len(o.PublicModel) > 128 || len(o.PrimaryModel) > 128 || len(o.ImageModel) > 128 {
		return errors.New("model names must be at most 128 bytes")
	}
	if o.ImageEnabled && o.PublicModel == o.ImageModel {
		return errors.New("public_model cannot delegate image generation to itself")
	}
	if o.PublicModel == o.PrimaryModel {
		return errors.New("public_model and primary_model must differ")
	}
	if o.ImageEnabled && o.ImageModel == "" {
		return errors.New("image_model is required when image_enabled is true")
	}
	if o.ImageEditEnabled && !o.ImageEnabled {
		return errors.New("image generation must be enabled before image editing")
	}
	return nil
}

func SaveModelOrchestration(o *ModelOrchestration, groups []string) error {
	if err := validateOrchestration(o); err != nil {
		return err
	}
	normalizedGroups := make([]string, 0, len(groups))
	for _, group := range groups {
		group = strings.TrimSpace(group)
		if group != "" && !slices.Contains(normalizedGroups, group) {
			normalizedGroups = append(normalizedGroups, group)
		}
	}
	groups = normalizedGroups
	var primaryAlias ModelOrchestration
	primaryQuery := DB.Where("public_model = ?", o.PrimaryModel)
	if o.Id != 0 {
		primaryQuery = primaryQuery.Where("id <> ?", o.Id)
	}
	if err := primaryQuery.First(&primaryAlias).Error; err == nil {
		return fmt.Errorf("primary_model %q cannot reference another orchestration model", o.PrimaryModel)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if o.ImageEnabled {
		var imageAlias ModelOrchestration
		if err := DB.Where("public_model = ?", o.ImageModel).First(&imageAlias).Error; err == nil {
			return fmt.Errorf("image_model %q cannot reference an orchestration model", o.ImageModel)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	for _, fallback := range o.ImageFallbacks() {
		if fallback == o.PublicModel || fallback == o.PrimaryModel {
			return fmt.Errorf("image fallback model %q conflicts with a public or primary model", fallback)
		}
		var alias ModelOrchestration
		if err := DB.Where("public_model = ?", fallback).First(&alias).Error; err == nil {
			return fmt.Errorf("image fallback model %q cannot reference an orchestration model", fallback)
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
	}
	var dependentCount int64
	dependentQuery := DB.Model(&ModelOrchestration{}).
		Where("(primary_model = ? OR (image_enabled = ? AND image_model = ?))", o.PublicModel, true, o.PublicModel)
	if o.Id != 0 {
		dependentQuery = dependentQuery.Where("id <> ?", o.Id)
	}
	if err := dependentQuery.Count(&dependentCount).Error; err != nil {
		return err
	}
	if dependentCount > 0 {
		return fmt.Errorf("public_model %q is already used as another orchestration target", o.PublicModel)
	}
	if err := o.SetGroups(groups); err != nil {
		return err
	}
	if o.Enabled {
		if len(groups) == 0 {
			return errors.New("allowed_groups must include at least one group for an enabled orchestration")
		}
		for _, target := range []string{o.PrimaryModel} {
			for _, group := range groups {
				var count int64
				if err := DB.Model(&Ability{}).Where(commonGroupCol+" = ? AND model = ? AND enabled = ?", group, target, true).Count(&count).Error; err != nil {
					return err
				}
				if count == 0 {
					return fmt.Errorf("primary model %q is not enabled in allowed group %q", target, group)
				}
			}
		}
		if o.ImageEnabled {
			imageModels := append([]string{o.ImageModel}, o.ImageFallbacks()...)
			for _, imageModel := range imageModels {
				for _, group := range groups {
					var count int64
					if err := DB.Model(&Ability{}).Where(commonGroupCol+" = ? AND model = ? AND enabled = ?", group, imageModel, true).Count(&count).Error; err != nil {
						return err
					}
					if count == 0 {
						return fmt.Errorf("image model %q is not enabled in allowed group %q", imageModel, group)
					}
				}
			}
		}
		var existingPublic int64
		if err := DB.Model(&Ability{}).Where("model = ?", o.PublicModel).Count(&existingPublic).Error; err != nil {
			return err
		}
		if existingPublic > 0 {
			return fmt.Errorf("public model %q already exists as a channel model", o.PublicModel)
		}
	}
	var other ModelOrchestration
	query := DB.Where("public_model = ?", o.PublicModel)
	if o.Id != 0 {
		query = query.Where("id <> ?", o.Id)
	}
	if err := query.First(&other).Error; err == nil {
		return fmt.Errorf("public model %q already exists", o.PublicModel)
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if o.CreatedTime == 0 {
		o.CreatedTime = time.Now().Unix()
	}
	o.UpdatedTime = time.Now().Unix()
	if o.Id == 0 {
		o.Version = 1
		return DB.Create(o).Error
	}
	// Compare and swap in the database so concurrent administrators and
	// multiple gateway instances cannot silently overwrite the same version.
	// Updates must never fall back to an insert after a concurrent deletion.
	if o.Version < 1 || o.Version >= 9007199254740991 {
		return ErrOrchestrationConflict
	}
	next := *o
	next.Version++
	result := DB.Model(&ModelOrchestration{}).Where("id = ? AND version = ?", o.Id, o.Version).
		Select("*").Omit("id", "created_time").Updates(&next)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrOrchestrationConflict
	}
	*o = next
	return nil
}

func ListModelOrchestrations() ([]ModelOrchestrationView, error) {
	var rows []ModelOrchestration
	if err := DB.Order("id desc").Find(&rows).Error; err != nil {
		return nil, err
	}
	result := make([]ModelOrchestrationView, 0, len(rows))
	for _, row := range rows {
		result = append(result, row.View())
	}
	return result, nil
}

func GetModelOrchestration(id int) (*ModelOrchestration, error) {
	var row ModelOrchestration
	if err := DB.First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func GetModelOrchestrationByPublicModel(publicModel string, enabledOnly bool) (*ModelOrchestration, error) {
	var row ModelOrchestration
	query := DB.Where("public_model = ?", strings.TrimSpace(publicModel))
	if enabledOnly {
		query = query.Where("enabled = ?", true)
	}
	if err := query.First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func DeleteModelOrchestration(id int) error {
	return DB.Delete(&ModelOrchestration{}, id).Error
}

func GetEnabledModelOrchestrations(groups []string) ([]ModelOrchestration, error) {
	var rows []ModelOrchestration
	if err := DB.Where("enabled = ?", true).Order("public_model asc").Find(&rows).Error; err != nil {
		return nil, err
	}
	result := make([]ModelOrchestration, 0, len(rows))
	for _, row := range rows {
		for _, group := range groups {
			if row.AllowsGroup(group) {
				result = append(result, row)
				break
			}
		}
	}
	return result, nil
}
