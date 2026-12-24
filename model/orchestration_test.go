package model

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

type orchestrationBeforeImageFallbacks struct {
	Id            int    `gorm:"primaryKey"`
	PublicModel   string `gorm:"size:128;not null;uniqueIndex"`
	PrimaryModel  string `gorm:"size:128;not null"`
	Description   string `gorm:"type:text"`
	Enabled       bool
	AllowedGroups string `gorm:"type:text"`
	ImageModel    string `gorm:"size:128"`
	ImageEnabled  bool
	CreatedTime   int64 `gorm:"bigint;not null"`
	UpdatedTime   int64 `gorm:"bigint;not null"`
}

func TestModelOrchestrationValidationAndGroupAccess(t *testing.T) {
	row := ModelOrchestration{
		PublicModel: "creative-auto", PrimaryModel: "text-main", Enabled: true,
		ImageEnabled: true, ImageModel: "image-main", ImageFallbackModels: []string{" image-backup ", "image-main", "image-backup"},
	}
	require.NoError(t, validateOrchestration(&row))
	assert.Equal(t, []string{"image-backup"}, row.ImageFallbacks())
	var persistedFallbacks []string
	require.NoError(t, common.UnmarshalJsonStr(row.ImageFallbacksJSON, &persistedFallbacks))
	assert.Equal(t, []string{"image-backup"}, persistedFallbacks)
	require.NoError(t, row.SetGroups([]string{"vip", " vip ", "default"}))
	assert.Equal(t, []string{"vip", "default"}, row.Groups())
	assert.True(t, row.AllowsGroup("vip"))
	assert.False(t, row.AllowsGroup("free"))
	emptyGroups := ModelOrchestration{PublicModel: "disabled-auto", PrimaryModel: "text-main"}
	assert.False(t, emptyGroups.AllowsGroup("default"))
	tooManyFallbacks := make([]string, maxOrchestrationImageFallbacks+1)
	for index := range tooManyFallbacks {
		tooManyFallbacks[index] = fmt.Sprintf("image-%d", index)
	}

	invalid := []ModelOrchestration{
		{PublicModel: "same", PrimaryModel: "same"},
		{PublicModel: "x", PrimaryModel: "y", ImageEnabled: true},
		{PublicModel: "x", PrimaryModel: "y", ImageEnabled: true, ImageModel: "x"},
		{PublicModel: string(make([]byte, 129)), PrimaryModel: "y"},
		{PublicModel: "x", PrimaryModel: "y", ImageFallbackModels: []string{string(make([]byte, 129))}},
		{PublicModel: "x", PrimaryModel: "y", ImageFallbackModels: tooManyFallbacks},
		{PublicModel: "x", PrimaryModel: "y", ImageEditEnabled: true},
		{PublicModel: "x", PrimaryModel: "y", MaxToolRounds: -1},
		{PublicModel: "x", PrimaryModel: "y", MaxToolCalls: 33},
		{PublicModel: "x", PrimaryModel: "y", MaxImages: 33},
		{PublicModel: "x", PrimaryModel: "y", TimeoutSeconds: 601},
	}
	for _, item := range invalid {
		assert.Error(t, validateOrchestration(&item))
	}
}

func TestModelOrchestrationCRUD(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) { testModelOrchestrationCRUD(t, dialect) })
	}
}

func testModelOrchestrationCRUD(t *testing.T, dialect string) {
	var driver gorm.Dialector
	switch dialect {
	case "sqlite":
		driver = sqlite.Open(":memory:")
	case "mysql":
		dsn := os.Getenv("TEST_MYSQL_DSN")
		if dsn == "" {
			t.Skip("TEST_MYSQL_DSN not configured")
		}
		driver = mysql.Open(dsn)
	case "postgres":
		dsn := os.Getenv("TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("TEST_POSTGRES_DSN not configured")
		}
		// Match the production connection and migration behavior.
		driver = postgresMigrationDialector{postgres.Dialector{Config: &postgres.Config{DSN: dsn, PreferSimpleProtocol: true}}}
	}
	db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: fmt.Sprintf("orch_%d_", os.Getpid())}})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	previousDB, previousType := DB, common.MainDatabaseType()
	DB = db
	common.SetMainDatabaseType(common.DatabaseType(dialect))
	initCol()
	t.Cleanup(func() {
		require.NoError(t, db.Table("orch_"+fmt.Sprint(os.Getpid())+"_model_orchestrations").Migrator().DropTable("orch_"+fmt.Sprint(os.Getpid())+"_model_orchestrations"))
		require.NoError(t, db.Table("orch_"+fmt.Sprint(os.Getpid())+"_abilities").Migrator().DropTable("orch_"+fmt.Sprint(os.Getpid())+"_abilities"))
		require.NoError(t, sqlDB.Close())
		DB = previousDB
		common.SetMainDatabaseType(previousType)
		initCol()
	})
	var version string
	query := "SELECT version()"
	if dialect == "sqlite" {
		query = "SELECT sqlite_version()"
	}
	require.NoError(t, db.Raw(query).Scan(&version).Error)
	t.Logf("database version %s", version)

	// Verify a fresh installation before exercising the upgrade path.
	for range 2 {
		require.NoError(t, db.AutoMigrate(&ModelOrchestration{}, &Ability{}))
		require.NoError(t, migrateModelOrchestrationLimits())
	}
	fresh := ModelOrchestration{PublicModel: "fresh-auto", PrimaryModel: "text-main"}
	require.NoError(t, SaveModelOrchestration(&fresh, nil))
	assert.False(t, fresh.Enabled)
	assert.Equal(t, 300, fresh.TimeoutSeconds)
	assert.EqualValues(t, 1, fresh.Version)
	require.NoError(t, db.Migrator().DropTable(&ModelOrchestration{}, &Ability{}))

	legacyTable := fmt.Sprintf("orch_%d_model_orchestrations", os.Getpid())
	require.NoError(t, db.Table(legacyTable).AutoMigrate(&orchestrationBeforeImageFallbacks{}))
	legacyRow := orchestrationBeforeImageFallbacks{PublicModel: "legacy-auto", PrimaryModel: "legacy-text", AllowedGroups: `["default"]`, CreatedTime: 10, UpdatedTime: 11}
	require.NoError(t, db.Table(legacyTable).Create(&legacyRow).Error)
	require.NoError(t, db.AutoMigrate(&ModelOrchestration{}, &Ability{}))
	require.NoError(t, migrateModelOrchestrationLimits())
	require.NoError(t, db.AutoMigrate(&ModelOrchestration{}, &Ability{}))
	require.NoError(t, migrateModelOrchestrationLimits())
	var upgradedLegacy ModelOrchestration
	require.NoError(t, db.First(&upgradedLegacy, legacyRow.Id).Error)
	assert.Equal(t, "legacy-auto", upgradedLegacy.PublicModel)
	assert.Equal(t, `["default"]`, upgradedLegacy.AllowedGroups)
	assert.Empty(t, upgradedLegacy.ImageFallbacks())
	assert.False(t, upgradedLegacy.ImageEditEnabled, "new image editing capability stays disabled for upgraded rows")
	assert.Equal(t, 4, upgradedLegacy.MaxToolRounds)
	assert.Equal(t, 8, upgradedLegacy.MaxToolCalls)
	assert.Equal(t, 8, upgradedLegacy.MaxImages)
	assert.Equal(t, 300, upgradedLegacy.TimeoutSeconds)
	assert.EqualValues(t, 1, upgradedLegacy.Version)
	require.NoError(t, db.Create(&Ability{Group: "default", Model: "text-main", ChannelId: 1, Enabled: true}).Error)
	require.NoError(t, db.Create(&Ability{Group: "vip", Model: "text-main", ChannelId: 2, Enabled: true}).Error)
	require.NoError(t, db.Create(&Ability{Group: "default", Model: "image-main", ChannelId: 1, Enabled: true}).Error)
	require.NoError(t, db.Create(&Ability{Group: "default", Model: "image-backup", ChannelId: 1, Enabled: true}).Error)

	row := ModelOrchestration{PublicModel: "creative-auto", PrimaryModel: "text-main", ImageModel: "image-main", ImageEnabled: true, ImageEditEnabled: true, ImageFallbackModels: []string{"image-backup"}, Enabled: true}
	row.MaxToolRounds, row.MaxToolCalls, row.MaxImages, row.TimeoutSeconds = 2, 3, 5, 60
	require.NoError(t, SaveModelOrchestration(&row, []string{"default"}))
	loaded, err := GetModelOrchestrationByPublicModel("creative-auto", true)
	require.NoError(t, err)
	assert.Equal(t, row.Id, loaded.Id)
	assert.True(t, loaded.AllowsGroup("default"))
	assert.False(t, loaded.AllowsGroup("vip"))
	assert.Equal(t, []string{"image-backup"}, loaded.ImageFallbacks())
	assert.True(t, loaded.ImageEditEnabled)
	assert.Equal(t, []string{"image-backup"}, loaded.View().ImageFallbackModels)
	require.NoError(t, db.AutoMigrate(&ModelOrchestration{}, &Ability{}))
	require.NoError(t, migrateModelOrchestrationLimits())
	var preserved ModelOrchestration
	require.NoError(t, db.First(&preserved, row.Id).Error)
	assert.Equal(t, *loaded, preserved)
	stale := *loaded
	loaded.Description = "saved by another administrator"
	require.NoError(t, SaveModelOrchestration(loaded, []string{"default"}))
	assert.Equal(t, stale.Version+1, loaded.Version)
	stale.Description = "stale editor overwrite"
	require.ErrorIs(t, SaveModelOrchestration(&stale, []string{"default"}), ErrOrchestrationConflict)
	current, err := GetModelOrchestration(row.Id)
	require.NoError(t, err)
	assert.Equal(t, loaded.Description, current.Description)
	// Independent administrators start from the same persisted version.
	// Exactly one database compare-and-swap may commit, including across
	// connections and instances without a process-local lock.
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, description := range []string{"concurrent editor A", "concurrent editor B"} {
		candidate := *current
		candidate.Description = description
		go func() {
			<-start
			results <- SaveModelOrchestration(&candidate, []string{"default"})
		}()
	}
	close(start)
	committed, conflicts := 0, 0
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			committed++
		case errors.Is(err, ErrOrchestrationConflict):
			conflicts++
		default:
			t.Fatalf("unexpected concurrent save error: %v", err)
		}
	}
	assert.Equal(t, 1, committed)
	assert.Equal(t, 1, conflicts)
	concurrent, err := GetModelOrchestration(row.Id)
	require.NoError(t, err)
	assert.Equal(t, current.Version+1, concurrent.Version)
	require.NoError(t, db.AutoMigrate(&ModelOrchestration{}))
	require.NoError(t, migrateModelOrchestrationLimits())
	reloaded, err := GetModelOrchestration(row.Id)
	require.NoError(t, err)
	assert.Equal(t, *concurrent, *reloaded, "migration preserves incremented versions and configuration")
	duplicateAtDB := *loaded
	duplicateAtDB.Id = 0
	require.Error(t, db.Create(&duplicateAtDB).Error, "unique alias survives migration")
	missingGroup := ModelOrchestration{PublicModel: "missing-group", PrimaryModel: "text-main", Enabled: true}
	assert.ErrorContains(t, SaveModelOrchestration(&missingGroup, []string{"default", "vip-missing"}), `allowed group "vip-missing"`)
	missingFallback := ModelOrchestration{PublicModel: "missing-fallback", PrimaryModel: "text-main", ImageModel: "image-main", ImageEnabled: true, ImageFallbackModels: []string{"not-enabled"}, Enabled: true}
	assert.ErrorContains(t, SaveModelOrchestration(&missingFallback, []string{"default"}), `image model "not-enabled" is not enabled`)

	rows, err := GetEnabledModelOrchestrations([]string{"vip", "default"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "creative-auto", rows[0].PublicModel)

	duplicate := ModelOrchestration{PublicModel: "creative-auto", PrimaryModel: "different"}
	assert.Error(t, SaveModelOrchestration(&duplicate, nil))
	cycle := ModelOrchestration{PublicModel: "cycle-auto", PrimaryModel: "creative-auto", Enabled: true}
	assert.Error(t, SaveModelOrchestration(&cycle, []string{"default"}))
	imageAlias := ModelOrchestration{PublicModel: "image-alias", PrimaryModel: "text-main", Enabled: false}
	require.NoError(t, SaveModelOrchestration(&imageAlias, nil))
	imageCycle := ModelOrchestration{PublicModel: "creative-image-alias", PrimaryModel: "text-main", ImageEnabled: true, ImageModel: "image-alias", Enabled: true}
	assert.Error(t, SaveModelOrchestration(&imageCycle, []string{"default"}))
	dependent := ModelOrchestration{PublicModel: "dependent-auto", PrimaryModel: "creative-auto", Enabled: false}
	require.NoError(t, db.Create(&dependent).Error)
	assert.ErrorContains(t, SaveModelOrchestration(&row, []string{"default"}), `already used as another orchestration target`)
	require.NoError(t, db.Create(&Ability{Group: "legacy", Model: "disabled-channel-name", ChannelId: 2, Enabled: false}).Error)
	conflictingAlias := ModelOrchestration{PublicModel: "disabled-channel-name", PrimaryModel: "text-main", Enabled: true}
	assert.Error(t, SaveModelOrchestration(&conflictingAlias, []string{"default"}))
	require.NoError(t, DeleteModelOrchestration(row.Id))
	require.NoError(t, DeleteModelOrchestration(dependent.Id))
	assert.Error(t, SaveModelOrchestration(loaded, []string{"default"}), "saving a deleted configuration must not recreate it")
	_, err = GetModelOrchestration(row.Id)
	assert.Error(t, err)
}
