package model

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// imageRevisionBuilderForTest mirrors the controller builder for the model
// package's transactional save path: build a revision when the channel carries
// an image execution config, nil otherwise. The adapter version is supplied
// directly because the service registry lives outside the model package.
func imageRevisionBuilderForTest(version string) ChannelRevisionBuilder {
	return func(ch *Channel) (*ChannelRevisionCreate, error) {
		if len(ch.ImageExecutionConfigBytes()) == 0 {
			return nil, nil
		}
		input, err := ch.BuildImageChannelRevision(version)
		if err != nil {
			return nil, err
		}
		return &input, nil
	}
}

func newImageChannelForTest(t *testing.T, name string) Channel {
	t.Helper()
	cfg := `{"defaults":{"generation":"sync","edit":"sync"}}`
	return Channel{
		Type:                 1, // ChannelTypeOpenAI
		Key:                  "test-key",
		Name:                 name,
		Group:                "default",
		Models:               "gpt-image-1",
		ImageExecutionConfig: &cfg,
	}
}

func countRevisions(t *testing.T, channelID int) int64 {
	t.Helper()
	var count int64
	require.NoError(t, DB.Model(&ChannelRevision{}).Where("channel_id = ?", channelID).Count(&count).Error)
	return count
}

func TestInsertChannelWithImageRevision_CreatesChannelAbilitiesAndRevision(t *testing.T) {
	truncateChannelRevisions(t)
	ch := newImageChannelForTest(t, "img-create")

	require.NoError(t, InsertChannelWithImageRevision(&ch, imageRevisionBuilderForTest("test-v1")))
	require.NotZero(t, ch.Id)

	// Channel, ability, and one revision all persisted.
	var db Channel
	require.NoError(t, DB.First(&db, ch.Id).Error)
	assert.Equal(t, countRevisions(t, ch.Id), int64(1))

	var revs []ChannelRevision
	require.NoError(t, DB.Where("channel_id = ?", ch.Id).Find(&revs).Error)
	require.Len(t, revs, 1)
	rev := revs[0]
	assert.Equal(t, "test-v1", rev.AdapterVersion)
	// Credential is a non-secret channel reference, not the key.
	assert.True(t, strings.HasPrefix(rev.CredentialRef, "channel:"))
	assert.NotContains(t, rev.CredentialRef, "test-key")
	// Endpoint froze the resolved type default (BaseURL nil).
	assert.NotEmpty(t, rev.Endpoint)
	// Settings is the versioned snapshot DTO.
	assert.Contains(t, string(rev.Settings), `"schema_version"`)
}

func TestInsertChannelWithImageRevision_NilBuilderSkipsRevision(t *testing.T) {
	truncateChannelRevisions(t)
	ch := newImageChannelForTest(t, "img-noop")

	require.NoError(t, InsertChannelWithImageRevision(&ch, nil))
	require.NotZero(t, ch.Id)
	assert.Equal(t, countRevisions(t, ch.Id), int64(0))
}

func TestTaskPluginRevisionReferencesImmutableTransport(t *testing.T) {
	truncateChannelRevisions(t)
	baseURL := "https://img-api.apinebula.cc"
	channel := Channel{Type: constant.ChannelTypeTaskPlugin, Name: "plugin-revision", Key: "test-key", BaseURL: &baseURL, Models: "apinebula-gpt-image-2.6"}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: "test-plugin", Proxy: "http://proxy.example:8080"})
	require.NoError(t, DB.Create(&channel).Error)
	builder := func(ch *Channel) (*ChannelRevisionCreate, error) {
		input, err := ch.BuildImageChannelRevision("task-plugin/v1")
		if err != nil {
			return nil, err
		}
		return &input, nil
	}
	require.NoError(t, UpdateChannelWithImageRevision(&channel, nil, builder))
	var stored Channel
	require.NoError(t, DB.First(&stored, channel.Id).Error)
	require.NotZero(t, stored.TaskChannelRevisionID)
	revision, err := GetChannelRevisionByID(stored.TaskChannelRevisionID)
	require.NoError(t, err)
	assert.Equal(t, baseURL, revision.Endpoint)
	assert.Equal(t, "http://proxy.example:8080", revision.Proxy)
	assert.NotContains(t, string(revision.Settings), "test-key")

	channel.BaseURL = func() *string { value := "https://new.example"; return &value }()
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: "test-plugin"})
	require.NoError(t, UpdateChannelWithImageRevision(&channel, nil, builder))
	require.NoError(t, DB.First(&stored, channel.Id).Error)
	newRevision, err := GetChannelRevisionByID(stored.TaskChannelRevisionID)
	require.NoError(t, err)
	assert.NotEqual(t, revision.ID, newRevision.ID)
	oldRevision, err := GetChannelRevisionByID(revision.ID)
	require.NoError(t, err)
	assert.Equal(t, "http://proxy.example:8080", oldRevision.Proxy)
}

func TestTaskPluginTagEditAdvancesCurrentRevisionPointer(t *testing.T) {
	truncateChannelRevisions(t)
	channel := Channel{
		Type: constant.ChannelTypeTaskPlugin, Name: "plugin-tag-edit", Key: "test-key",
		Models: "apinebula-gpt-image-2.6", Tag: func() *string { value := "wis964-tag"; return &value }(),
	}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: "test-plugin"})
	require.NoError(t, DB.Create(&channel).Error)
	builder := func(ch *Channel) (*ChannelRevisionCreate, error) {
		input, err := ch.BuildImageChannelRevision("task-plugin/v1")
		if err != nil {
			return nil, err
		}
		return &input, nil
	}
	require.NoError(t, UpdateChannelWithImageRevision(&channel, nil, builder))
	var before Channel
	require.NoError(t, DB.First(&before, channel.Id).Error)

	mapping := `{"apinebula-gpt-image-2.6":"gpt-image-2.6"}`
	require.NoError(t, EditChannelByTagWithImageRevision("wis964-tag", nil, &mapping, nil, nil, nil, nil, nil, nil, builder))

	var after Channel
	require.NoError(t, DB.First(&after, channel.Id).Error)
	assert.NotEqual(t, before.TaskChannelRevisionID, after.TaskChannelRevisionID,
		"the tag edit must move the current revision pointer so new submissions use the new mapping")
	var oldRevision ChannelRevision
	require.NoError(t, DB.First(&oldRevision, before.TaskChannelRevisionID).Error)
	assert.NotContains(t, string(oldRevision.Settings), "gpt-image-2.6",
		"the old revision keeps the mapping that in-flight tasks were accepted with")
}

func TestTaskInsertAndRevisionDeleteAreSerialized(t *testing.T) {
	useConcurrentSQLiteDB(t, "task_revision_delete_race", &Channel{}, &ChannelRevision{}, &Task{}, &ImageTaskExecution{})
	channel := Channel{Type: constant.ChannelTypeTaskPlugin, Key: "test-key", Name: "task-revision-race"}
	require.NoError(t, DB.Create(&channel).Error)
	revision, err := CreateChannelRevision(ChannelRevisionCreate{
		ChannelID: channel.Id, Endpoint: "https://example.com", CredentialRef: "channel:" + string(rune('0'+channel.Id%10)), AdapterVersion: "task-plugin/v1",
	})
	require.NoError(t, err)
	task := &Task{
		TaskID: "task_revision_race", Platform: "apinebula-connect", UserId: 1, ChannelId: channel.Id,
		Status: TaskStatusQueued, SubmitTime: 1, Action: "generate",
		PrivateData: TaskPrivateData{ChannelRevisionID: revision.ID, UpstreamTaskID: "upstream-1"},
	}

	start := make(chan struct{})
	var insertErr, deleteErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		insertErr = task.Insert()
	}()
	go func() {
		defer wg.Done()
		<-start
		deleteErr = DeleteChannelRevision(revision.ID)
	}()
	close(start)
	wg.Wait()

	if insertErr == nil {
		require.ErrorIs(t, deleteErr, ErrChannelRevisionInUse)
		return
	}
	require.NoError(t, deleteErr)
}

func TestChannelDeleteBlocksOnNonTerminalTask(t *testing.T) {
	truncateChannelRevisions(t)
	channel := Channel{Type: constant.ChannelTypeTaskPlugin, Key: "test-key", Name: "channel-delete-guard"}
	require.NoError(t, DB.Create(&channel).Error)
	task := &Task{
		TaskID: "task_channel_delete_guard", Platform: "apinebula-connect", UserId: 1, ChannelId: channel.Id,
		Status: TaskStatusQueued, SubmitTime: 1, Action: "generate",
	}
	require.NoError(t, DB.Create(task).Error)

	err := channel.Delete()
	require.ErrorIs(t, err, ErrChannelInUse)
	_, err = BatchDeleteChannels([]int{channel.Id})
	require.ErrorIs(t, err, ErrChannelInUse)

	require.NoError(t, DB.Model(task).Update("status", TaskStatusSuccess).Error)
	require.NoError(t, channel.Delete())
}

func TestTaskInsertAndChannelDeleteAreSerialized(t *testing.T) {
	useConcurrentSQLiteDB(t, "task_channel_delete_race", &Channel{}, &ChannelRevision{}, &Ability{}, &Task{}, &ImageTaskExecution{})
	channel := Channel{Type: constant.ChannelTypeTaskPlugin, Key: "test-key", Name: "task-channel-delete-race"}
	require.NoError(t, DB.Create(&channel).Error)
	task := &Task{
		TaskID: "task_channel_delete_race", Platform: "apinebula-connect", UserId: 1, ChannelId: channel.Id,
		Status: TaskStatusQueued, SubmitTime: 1, Action: "generate",
	}

	start := make(chan struct{})
	var insertErr, deleteErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		insertErr = task.Insert()
	}()
	go func() {
		defer wg.Done()
		<-start
		deleteErr = channel.Delete()
	}()
	close(start)
	wg.Wait()

	// Exactly one side must win. A successful insert means the task references a
	// live channel; a successful delete means no task was left behind.
	if insertErr == nil {
		require.ErrorIs(t, deleteErr, ErrChannelInUse)
		return
	}
	require.NoError(t, deleteErr)
	var count int64
	require.NoError(t, DB.Model(&Task{}).Where("channel_id = ?", channel.Id).Count(&count).Error)
	assert.Zero(t, count)
}

// sqlRecorder captures the statement text GORM emits so a test can assert on
// the order of writes inside a transaction.
type sqlRecorder struct {
	logger.Interface
	mu      sync.Mutex
	queries []string
}

func (r *sqlRecorder) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	query, _ := fc()
	r.mu.Lock()
	r.queries = append(r.queries, query)
	r.mu.Unlock()
}

func (r *sqlRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.queries...)
}

// A task without a pinned revision still serializes against channel deletion
// through the channel fence. The concurrent test above can pass by timing luck
// on SQLite, so this one asserts the fence statement itself is issued before
// the task row is written.
func TestTaskInsertWithoutRevisionTakesChannelFence(t *testing.T) {
	useConcurrentSQLiteDB(t, "task_channel_fence_no_revision", &Channel{}, &ChannelRevision{}, &Ability{}, &Task{})
	channel := Channel{Type: constant.ChannelTypeTaskPlugin, Key: "test-key", Name: "task-channel-fence-no-revision"}
	require.NoError(t, DB.Create(&channel).Error)

	recorder := &sqlRecorder{Interface: logger.Discard}
	session := DB.Session(&gorm.Session{Logger: recorder})
	previous := DB
	DB = session
	t.Cleanup(func() { DB = previous })

	task := &Task{
		TaskID: "task_channel_fence_no_revision", Platform: "apinebula-connect", UserId: 1, ChannelId: channel.Id,
		Status: TaskStatusQueued, SubmitTime: 1, Action: "generate",
	}
	require.NoError(t, task.Insert())

	queries := recorder.snapshot()
	fenceAt, insertAt := -1, -1
	for i, query := range queries {
		normalized := strings.ToLower(query)
		if fenceAt < 0 && strings.Contains(normalized, "update `channels`") && strings.Contains(normalized, "image_revision_number") {
			fenceAt = i
		}
		if insertAt < 0 && strings.HasPrefix(normalized, "insert into `tasks`") {
			insertAt = i
		}
	}
	require.NotEqual(t, -1, fenceAt, "the channel fence must be issued; got %v", queries)
	require.NotEqual(t, -1, insertAt, "the task row must be written; got %v", queries)
	assert.Less(t, fenceAt, insertAt, "the fence must precede the task insert")
}

func TestInsertChannelWithImageRevision_BuilderErrorRollsBackSave(t *testing.T) {
	truncateChannelRevisions(t)
	ch := newImageChannelForTest(t, "img-rollback")

	errBuilder := ChannelRevisionBuilder(func(*Channel) (*ChannelRevisionCreate, error) {
		return nil, errors.New("revision boom")
	})
	err := InsertChannelWithImageRevision(&ch, errBuilder)
	require.Error(t, err)

	// Atomicity: the channel write must be rolled back so an image-capable
	// channel is never persisted without its matching revision.
	var count int64
	require.NoError(t, DB.Model(&Channel{}).Where("name = ?", "img-rollback").Count(&count).Error)
	assert.Zero(t, count, "channel must not persist when revision creation fails")
	assert.Equal(t, countRevisions(t, ch.Id), int64(0))
}

func TestUpdateChannelWithImageRevision_CreatesNewRevisionKeepingOld(t *testing.T) {
	truncateChannelRevisions(t)
	ch := newImageChannelForTest(t, "img-update")
	require.NoError(t, InsertChannelWithImageRevision(&ch, imageRevisionBuilderForTest("test-v1")))

	var firstRevs []ChannelRevision
	require.NoError(t, DB.Where("channel_id = ?", ch.Id).Order("revision_number").Find(&firstRevs).Error)
	require.Len(t, firstRevs, 1)
	first := firstRevs[0]

	// Second save: change a mutable field and freeze a new revision.
	ch.Name = "img-update-renamed"
	require.NoError(t, UpdateChannelWithImageRevision(&ch, nil, imageRevisionBuilderForTest("test-v1")))

	var allRevs []ChannelRevision
	require.NoError(t, DB.Where("channel_id = ?", ch.Id).Order("revision_number").Find(&allRevs).Error)
	require.Len(t, allRevs, 2)

	// New revision is allocated after the first.
	assert.Greater(t, allRevs[1].RevisionNumber, first.RevisionNumber)
	// The old revision is immutable: its frozen endpoint/number are unchanged.
	assert.Equal(t, first.RevisionNumber, allRevs[0].RevisionNumber)
	assert.Equal(t, first.Endpoint, allRevs[0].Endpoint)
}

func TestUpdateChannelWithImageRevision_BuilderErrorRollsBackUpdate(t *testing.T) {
	truncateChannelRevisions(t)
	ch := newImageChannelForTest(t, "img-update-rb")
	require.NoError(t, InsertChannelWithImageRevision(&ch, imageRevisionBuilderForTest("test-v1")))
	originalName := ch.Name

	ch.Name = "should-not-persist"
	err := UpdateChannelWithImageRevision(&ch, nil, ChannelRevisionBuilder(func(*Channel) (*ChannelRevisionCreate, error) {
		return nil, errors.New("revision boom")
	}))
	require.Error(t, err)

	// Atomicity: the field update and any revision must be rolled back.
	var db Channel
	require.NoError(t, DB.First(&db, ch.Id).Error)
	assert.Equal(t, originalName, db.Name, "update must roll back when revision creation fails")
	assert.Equal(t, countRevisions(t, ch.Id), int64(1), "no extra revision after rollback")
}

func TestImageRevision_FreezesRuntimeProviderFields(t *testing.T) {
	truncateChannelRevisions(t)
	cfg := `{"defaults":{"generation":"sync","edit":"sync"}}`
	paramBefore := `{"quality":"standard"}`
	headerBefore := `{"X-Tenant":"t1"}`
	ch := Channel{
		Type:                 1,
		Key:                  "k",
		Name:                 "freeze",
		Group:                "default",
		Models:               "m1",
		ImageExecutionConfig: &cfg,
		ParamOverride:        &paramBefore,
		HeaderOverride:       &headerBefore,
	}
	require.NoError(t, InsertChannelWithImageRevision(&ch, imageRevisionBuilderForTest("v1")))

	var firstRevs []ChannelRevision
	require.NoError(t, DB.Where("channel_id = ?", ch.Id).Find(&firstRevs).Error)
	require.Len(t, firstRevs, 1)
	firstSettings := firstRevs[0].Settings

	// Mutate runtime-consumed provider fields and save a new revision.
	paramAfter := `{"quality":"hd"}`
	ch.ParamOverride = &paramAfter
	require.NoError(t, UpdateChannelWithImageRevision(&ch, nil, imageRevisionBuilderForTest("v1")))

	var allRevs []ChannelRevision
	require.NoError(t, DB.Where("channel_id = ?", ch.Id).Order("revision_number").Find(&allRevs).Error)
	require.Len(t, allRevs, 2)

	// Immutable: the first revision's snapshot is byte-identical after the edit.
	assert.Equal(t, firstSettings, allRevs[0].Settings)

	// The old revision still freezes the pre-edit values; the new one the new.
	var snapOld imageChannelRevisionSnapshot
	require.NoError(t, common.Unmarshal(allRevs[0].Settings, &snapOld))
	assert.Equal(t, paramBefore, snapOld.ParamOverride)
	assert.Equal(t, headerBefore, snapOld.HeaderOverride)
	var snapNew imageChannelRevisionSnapshot
	require.NoError(t, common.Unmarshal(allRevs[1].Settings, &snapNew))
	assert.Equal(t, paramAfter, snapNew.ParamOverride)
}

func TestUpdateChannelWithImageRevision_StaleEditKeepsRefreshedCredential(t *testing.T) {
	truncateChannelRevisions(t)
	channel := newImageChannelForTest(t, "stale-credential-edit")
	require.NoError(t, InsertChannelWithImageRevision(&channel, imageRevisionBuilderForTest("v1")))
	_, err := UpdateChannelLocked(channel.Id, func(stored *Channel) error {
		stored.Key = "refreshed-credential"
		stored.OtherInfo = `{"refresh_state":"current"}`
		return nil
	})
	require.NoError(t, err)

	channel.Name = "edited-name"
	require.NoError(t, UpdateChannelWithImageRevision(&channel, nil, imageRevisionBuilderForTest("v1")))

	var stored Channel
	require.NoError(t, DB.First(&stored, channel.Id).Error)
	assert.Equal(t, "edited-name", stored.Name)
	assert.Equal(t, "refreshed-credential", stored.Key)
	assert.Equal(t, `{"refresh_state":"current"}`, stored.OtherInfo)
	assert.Equal(t, int64(2), countRevisions(t, channel.Id))
}

func TestUpdateChannelWithImageRevisionLocked_RevisionFailureRollsBackKeyAndAbilities(t *testing.T) {
	useScheduledChannelDatabase(t)
	require.NoError(t, DB.AutoMigrate(&ChannelRevision{}))
	t.Cleanup(func() { require.NoError(t, DB.Migrator().DropTable(&ChannelRevision{})) })
	channel := newImageChannelForTest(t, "atomic-key-edit")
	require.NoError(t, InsertChannelWithImageRevision(&channel, imageRevisionBuilderForTest("v1")))
	before := channel
	channel.Models = "replacement-model"

	err := UpdateChannelWithImageRevisionLocked(&channel, nil, func(*Channel) (*ChannelRevisionCreate, error) {
		return nil, errors.New("revision rejected")
	}, func(stored *Channel) error {
		stored.Key = "replacement-key"
		return nil
	})

	require.EqualError(t, err, "revision rejected")
	var stored Channel
	require.NoError(t, DB.First(&stored, channel.Id).Error)
	assert.Equal(t, before.Key, stored.Key)
	assert.Equal(t, before.Models, stored.Models)
	var abilities []Ability
	require.NoError(t, DB.Where("channel_id = ?", channel.Id).Find(&abilities).Error)
	require.Len(t, abilities, 1)
	assert.Equal(t, before.Models, abilities[0].Model)
	assert.Equal(t, int64(1), countRevisions(t, channel.Id))
}

func TestUpdateChannelWithImageRevisionLocked_AppendUsesCurrentKeyAndKeepsStatus(t *testing.T) {
	useScheduledChannelDatabase(t)
	require.NoError(t, DB.AutoMigrate(&ChannelRevision{}))
	t.Cleanup(func() { require.NoError(t, DB.Migrator().DropTable(&ChannelRevision{})) })
	channel := newImageChannelForTest(t, "append-refreshed-key")
	channel.ChannelInfo.IsMultiKey = true
	channel.ChannelInfo.MultiKeySize = 1
	require.NoError(t, InsertChannelWithImageRevision(&channel, imageRevisionBuilderForTest("v1")))
	_, err := UpdateChannelLocked(channel.Id, func(stored *Channel) error {
		stored.Key = "refreshed-key"
		stored.ChannelInfo.MultiKeyStatusList = map[int]int{0: common.ChannelStatusManuallyDisabled}
		return nil
	})
	require.NoError(t, err)

	require.NoError(t, UpdateChannelWithImageRevisionLocked(&channel, nil, imageRevisionBuilderForTest("v1"), func(stored *Channel) error {
		stored.Key += "\nappended-key"
		return nil
	}))

	var stored Channel
	require.NoError(t, DB.First(&stored, channel.Id).Error)
	assert.Equal(t, "refreshed-key\nappended-key", stored.Key)
	assert.Equal(t, 2, stored.ChannelInfo.MultiKeySize)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, stored.ChannelInfo.MultiKeyStatusList[0])
	assert.Equal(t, int64(2), countRevisions(t, channel.Id))
}

func TestBatchInsertChannelsWithImageRevision_AllSucceed(t *testing.T) {
	truncateChannelRevisions(t)
	cfg := `{"defaults":{"generation":"sync"}}`
	channels := []Channel{
		{Type: 1, Key: "k1", Name: "ok1", Group: "default", Models: "m", ImageExecutionConfig: &cfg},
		{Type: 1, Key: "k2", Name: "ok2", Group: "default", Models: "m", ImageExecutionConfig: &cfg},
	}
	require.NoError(t, BatchInsertChannelsWithImageRevision(channels, imageRevisionBuilderForTest("v1")))

	var channelCount int64
	require.NoError(t, DB.Model(&Channel{}).Where("name IN ?", []string{"ok1", "ok2"}).Count(&channelCount).Error)
	assert.Equal(t, int64(2), channelCount)

	var revCount int64
	require.NoError(t, DB.Model(&ChannelRevision{}).Count(&revCount).Error)
	assert.Equal(t, int64(2), revCount, "one revision per channel")
}

func TestBatchInsertChannelsWithImageRevision_NthFailureRollsBackWholeBatch(t *testing.T) {
	truncateChannelRevisions(t)
	cfg := `{"defaults":{"generation":"sync"}}`
	channels := []Channel{
		{Type: 1, Key: "k1", Name: "b1", Group: "default", Models: "m", ImageExecutionConfig: &cfg},
		{Type: 1, Key: "k2", Name: "b2", Group: "default", Models: "m", ImageExecutionConfig: &cfg},
		{Type: 1, Key: "k3", Name: "b3", Group: "default", Models: "m", ImageExecutionConfig: &cfg},
	}
	// Builder fails on the 2nd channel, after the 1st is already created in tx.
	calls := 0
	failingBuilder := ChannelRevisionBuilder(func(c *Channel) (*ChannelRevisionCreate, error) {
		calls++
		if calls == 2 {
			return nil, errors.New("batch boom")
		}
		input, err := c.BuildImageChannelRevision("v1")
		if err != nil {
			return nil, err
		}
		return &input, nil
	})

	err := BatchInsertChannelsWithImageRevision(channels, failingBuilder)
	require.Error(t, err)

	// All-or-nothing: the entire batch (channels + abilities + revisions) is
	// rolled back so a retry never produces a partial or duplicated batch.
	var channelCount int64
	require.NoError(t, DB.Model(&Channel{}).Where("name IN ?", []string{"b1", "b2", "b3"}).Count(&channelCount).Error)
	assert.Zero(t, channelCount, "entire batch must roll back on Nth failure")

	var revCount int64
	require.NoError(t, DB.Model(&ChannelRevision{}).Count(&revCount).Error)
	assert.Zero(t, revCount)
}

func TestUpdateChannelWithImageRevision_ExplicitNullClearPersists(t *testing.T) {
	truncateChannelRevisions(t)
	ch := newImageChannelForTest(t, "img-clear")
	require.NoError(t, InsertChannelWithImageRevision(&ch, imageRevisionBuilderForTest("v1")))
	require.Equal(t, countRevisions(t, ch.Id), int64(1))
	originalAbilityCount := countAbilities(t, ch.Id)

	// Simulate an explicit PATCH {image_execution_config: null}: the field is
	// cleared and the controller lists it in nullColumns so the write path
	// persists SQL NULL instead of silently keeping the old value (GORM struct
	// Updates would otherwise skip the nil pointer).
	ch.ImageExecutionConfig = nil
	err := UpdateChannelWithImageRevision(&ch, []string{"image_execution_config"}, imageRevisionBuilderForTest("v1"))
	require.NoError(t, err)

	// Re-query the DB and assert the column is actually NULL, not the old config.
	var dbCh Channel
	require.NoError(t, DB.First(&dbCh, ch.Id).Error)
	assert.Nil(t, dbCh.ImageExecutionConfig, "explicit null must persist as SQL NULL, not the prior value")

	// Clearing the config makes the channel non-image-capable: no new revision.
	assert.Equal(t, countRevisions(t, ch.Id), int64(1), "no new revision after clearing config")
	// Abilities are untouched by the config clear.
	assert.Equal(t, originalAbilityCount, countAbilities(t, ch.Id))
}
