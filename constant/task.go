package constant

import (
	"slices"
	"strconv"
)

type TaskPlatform string

const (
	TaskPlatformSuno       TaskPlatform = "suno"
	TaskPlatformMidjourney              = "mj"
	// TaskPlatformWischoicerImage is the platform value carried by Wischoicer
	// single-image tasks (§6.1). The legacy Suno/video poller and the legacy
	// timeout sweep must never process them: image tasks are driven by the
	// image_task_execution scheduler with their own submit/poll/cancel/refund
	// path (§7.3). Defined before any image task is created so the legacy paths
	// exclude it from day one rather than treating it as an unknown video
	// platform that falls into the default UpdateVideoTasks branch.
	TaskPlatformWischoicerImage = "wis_image"
)

// IsImageTaskPlatform reports whether a platform belongs to the Wischoicer
// single-image task family that the legacy poller and timeout sweep must skip.
func IsImageTaskPlatform(p TaskPlatform) bool {
	return p == TaskPlatformWischoicerImage
}

// LegacyPollingPlatformValues is the closed, positive allowlist of task
// platforms the legacy Suno/video poller, timeout sweep, and the
// async_task_poll existence gate may touch (§7.3). It is Suno plus the
// numeric-string platform of every channel type with a registered video
// adaptor. Midjourney has its own poller and is intentionally absent; image
// tasks (wis_image) and any unknown platform are not members, so the legacy DB
// queries exclude them before ORDER/LIMIT — a fail-closed boundary, not a
// post-limit denylist that image tasks could starve.
//
// Keep in sync with the video adaptors registered in relay.GetTaskAdaptor: when
// a new video channel type is registered there, add it here too, or its tasks
// will be fail-closed out of the legacy poller.
func LegacyPollingPlatformValues() []string {
	return []string{
		string(TaskPlatformSuno),
		strconv.Itoa(ChannelTypeAli),
		strconv.Itoa(ChannelTypeKling),
		strconv.Itoa(ChannelTypeJimeng),
		strconv.Itoa(ChannelTypeVertexAi),
		strconv.Itoa(ChannelTypeVidu),
		strconv.Itoa(ChannelTypeDoubaoVideo),
		strconv.Itoa(ChannelTypeVolcEngine),
		strconv.Itoa(ChannelTypeSora),
		strconv.Itoa(ChannelTypeOpenAI),
		strconv.Itoa(ChannelTypeGemini),
		strconv.Itoa(ChannelTypeMiniMax),
		strconv.Itoa(ChannelTypeTaskPlugin),
	}
}

// IsLegacyPollingPlatform reports whether a platform is in the legacy polling
// allowlist. It backs the in-memory secondary guard; the SQL platform-IN
// filter on the legacy queries is the primary isolation.
func IsLegacyPollingPlatform(p TaskPlatform) bool {
	return slices.Contains(LegacyPollingPlatformValues(), string(p))
}

// PollingPlatformValues returns the closed platform set the shared poller may
// touch. Registered task plugins are admitted only while their published
// generation still serves them. Midjourney and Wischoicer image tasks keep
// their own schedulers.
func PollingPlatformValues(taskPlugins []string) []string {
	polling := LegacyPollingPlatformValues()
	values := make([]string, 0, len(polling)+len(legacyHistoricalPlatformAliases)+len(taskPlugins))
	values = append(values, polling...)
	values = append(values, taskPlugins...)
	return values
}

// IsPollingPlatform reports whether one platform is in the supplied task
// plugin set or in the fixed legacy poller set.
func IsPollingPlatform(p TaskPlatform, taskPlugins []string) bool {
	return IsLegacyPollingPlatform(p) || slices.Contains(taskPlugins, string(p))
}

// legacyHistoricalPlatformAliases names the Task.Platform values written before
// commit b3c4d972 migrated video platforms from named strings to channel-type
// numeric strings. Production no longer creates rows with these platforms, but
// unfinished historical rows may still exist. They have no provider adaptor, so
// they cannot be polled, but the legacy timeout sweep still owes them
// failure/finalize (sweepTimedOutTasks marks them FAILURE; its legacyTaskCutoff
// branch avoids refunding them). Limited to the two attested aliases.
var legacyHistoricalPlatformAliases = []string{"kling", "jimeng"}

// TimeoutPlatformValues is the superset of platforms the shared timeout sweep
// may converge: every currently-pollable platform plus the attested historical
// named-string aliases. Used by GetTimedOutUnfinishedTasks so pre-b3c4d972
// kling/jimeng rows are still swept to failure, while wis_image, Midjourney,
// and unknown platforms remain excluded. It is a strict superset of
// PollingPlatformValues with the same task plugin set.
func TimeoutPlatformValues(taskPlugins []string) []string {
	polling := PollingPlatformValues(taskPlugins)
	out := make([]string, 0, len(polling)+len(legacyHistoricalPlatformAliases))
	out = append(out, polling...)
	out = append(out, legacyHistoricalPlatformAliases...)
	return out
}

// IsTimeoutPlatform reports whether a platform is in the timeout convergence
// superset (pollable platforms + historical named-string aliases).
func IsTimeoutPlatform(p TaskPlatform, taskPlugins []string) bool {
	return IsPollingPlatform(p, taskPlugins) || slices.Contains(legacyHistoricalPlatformAliases, string(p))
}

const (
	SunoActionMusic  = "MUSIC"
	SunoActionLyrics = "LYRICS"

	TaskActionImageToVideo     = "image_to_video"
	TaskActionTextToVideo      = "text_to_video"
	TaskActionFirstTailToVideo = "first_tail_to_video"
	TaskActionReferenceToVideo = "reference_to_video"
	TaskActionRemix            = "remix"
)

// Legacy task action constants remain available for persisted-task and test
// compatibility. New code should use the canonical action constants above;
// NormalizeTaskAction maps the legacy wire values to them.
const (
	TaskActionGenerate          = "generate"
	TaskActionTextGenerate      = "textGenerate"
	TaskActionFirstTailGenerate = "firstTailGenerate"
	TaskActionReferenceGenerate = "referenceGenerate"
	TaskActionRemixGenerate     = "remixGenerate"
)

// SunoModel2Action preserves the legacy Suno model-to-action lookup used by
// clients that still submit the pre-plugin task model names.
var SunoModel2Action = map[string]string{
	"suno_music":  SunoActionMusic,
	"suno_lyrics": SunoActionLyrics,
}

var legacyTaskActionAliases = map[string]string{
	"generate":          TaskActionImageToVideo,
	"textGenerate":      TaskActionTextToVideo,
	"firstTailGenerate": TaskActionFirstTailToVideo,
	"referenceGenerate": TaskActionReferenceToVideo,
	"remixGenerate":     TaskActionRemix,
}

// TaskPluginEnabled is the master switch for the whole task-plugin system.
// When disabled, factory and override plugins both stop serving.
var TaskPluginEnabled = true

// NormalizeTaskAction maps persisted legacy action names to the canonical task
// action vocabulary. Unknown platform-specific actions pass through unchanged.
func NormalizeTaskAction(action string) string {
	if canonical, ok := legacyTaskActionAliases[action]; ok {
		return canonical
	}
	return action
}
