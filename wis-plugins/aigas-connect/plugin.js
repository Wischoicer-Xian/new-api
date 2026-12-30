const IMAGE_MODELS = [
  "gpt-image-2",
  "gpt-image-2.5",
  "gpt-image-2.6",
  "gpt-image-2pro",
  "gpt-image-2pro-4k",
  "gpt-image-2.5-flare",
  "gpt-image-2.5-sunburst",
  "gemini-3-pro-image-preview",
  "gemini-3.1-flash-image-preview",
  "nano-banana-2",
  "nano-banana-3",
  "nano-banana-3-8k",
  "nano-banana-pro",
  "seedream-5.5-1.5k",
  "seedream-5.5-2k",
  "seedream-5.5-3k",
  "mj-imagine",
];

// All AIGAS video models (tagged 视频 in AIGAS /api/pricing, including
// sd-2.6-flash-720-fixed which is billed as a video model upstream).
const VIDEO_MODELS = [
  "doubao-seedance-2-0-260128",
  "doubao-seedance-2-0-fast-260128",
  "doubao-seedance-2-0-mini-260615",
  "doubao-seedance-2-5-260628",
  "happywan-1080",
  "happywan-1080-fixed-novideo",
  "happywan-1080-novideo",
  "happywan-480",
  "happywan-480-fixed-novideo",
  "happywan-480-novideo",
  "happywan-720",
  "happywan-720-fixed-novideo",
  "happywan-720-novideo",
  "kling-4.5-1080",
  "kling-4.5-480",
  "minimax-h3-768P",
  "minimax-h3-官方版-1080p",
  "minimax-h3-官方版-768p",
  "muse-video-2.0",
  "muse-video-2.0-edit",
  "muse-video-2.0-extend",
  "pixverse-v7-1080",
  "pixverse-v7-2k",
  "pixverse-v7-480",
  "pixverse-v7-720",
  "sd-2-fast-480",
  "sd-2-fast-480-novideo",
  "sd-2-fast-720",
  "sd-2-fast-720-novideo",
  "sd-2-mini-480",
  "sd-2-mini-480-novideo",
  "sd-2-mini-720",
  "sd-2-mini-720-novideo",
  "sd-2-vip-1080",
  "sd-2-vip-1080-novideo",
  "sd-2-vip-480",
  "sd-2-vip-480-novideo",
  "sd-2-vip-4k",
  "sd-2-vip-4k-novideo",
  "sd-2-vip-720",
  "sd-2-vip-720-novideo",
  "sd-2.0-720-900",
  "sd-2.0-720P-官转版",
  "sd-2.0-fast-官方版-480p",
  "sd-2.0-fast-官方版-720p",
  "sd-2.0-mini-官方版-480p",
  "sd-2.0-mini-官方版-720p",
  "sd-2.0-官方版-480p",
  "sd-2.0-官方版-720p",
  "sd-2.5-1080-final",
  "sd-2.5-1080P",
  "sd-2.5-1080P-novideo",
  "sd-2.5-480-draft",
  "sd-2.5-480-fixed",
  "sd-2.5-480P",
  "sd-2.5-480P-novideo",
  "sd-2.5-480P-限时特价",
  "sd-2.5-4K-novideo",
  "sd-2.5-4k",
  "sd-2.5-720-301010vip",
  "sd-2.5-720P",
  "sd-2.5-720P-novideo",
  "sd-2.5-720P-限时特价",
  "sd-2.5-flash-480-novideo",
  "sd-2.5-flash-480P",
  "sd-2.5-flash-720P",
  "sd-2.5-flash-720anci",
  "sd-2.5-官方版-1080p",
  "sd-2.5-官方版-480p",
  "sd-2.5-官方版-720p",
  "sd-2.6-1080",
  "sd-2.6-1080-novideo",
  "sd-2.6-4k",
  "sd-2.6-4k-novideo",
  "sd-2.6-720",
  "sd-2.6-720-novideo",
  "sd-2.6-flash-1080",
  "sd-2.6-flash-1080-novideo",
  "sd-2.6-flash-480",
  "sd-2.6-flash-480-fixed",
  "sd-2.6-flash-720",
  "sd-2.6-flash-720-fixed",
  "sd-2.6-flash-720-novideo",
  "wan3.0-1080p-prime-官方版",
  "wan3.0-1080p-官方版",
  "wan3.0-480p-prime-官方版",
  "wan3.0-480p-官方版",
  "wan3.0-720p-prime-官方版",
  "wan3.0-720p-官方版",
];

const AUDIO_TTS_MODELS = ["seed-tts-3"];
const AUDIO_GEN_MODELS = ["seed-audio-1.5"];

// Models whose AIGAS /v1/models entry advertises image-generation and/or
// openai-video, but whose upstream pricing is token-based text. Keep them
// declared so a channel's dynamic /v1/models sync can use them, but reject
// them at task submission so they are never misrouted into image/video tasks
// (they belong on a Type-60 New API text channel).
const TEXT_OVERLAP_MODELS = [
  "MiniMax-M4",
  "gpt-6.2-astra",
  "gpt-6.2-sol",
  "gpt-6.3-astra",
  "deepseek-v4.1-flash-vip",
];

const IMAGE_MODEL_SET = new Set(IMAGE_MODELS);
const VIDEO_MODEL_SET = new Set(VIDEO_MODELS);
const AUDIO_TTS_MODEL_SET = new Set(AUDIO_TTS_MODELS);
const AUDIO_GEN_MODEL_SET = new Set(AUDIO_GEN_MODELS);
const TEXT_OVERLAP_MODEL_SET = new Set(TEXT_OVERLAP_MODELS);

const IMAGE_USAGE_SCHEMA = {
  image_count: {
    type: "number",
    unit: "count",
    unitLabel: { en: "image", zh: "张" },
    description: { en: "Image generation or editing unit price", zh: "图片生成或编辑单价" },
  },
  operation: {
    enum: ["generate", "edit"],
    enumLabels: {
      generate: { en: "Generate image", zh: "生成图片" },
      edit: { en: "Edit image", zh: "编辑图片" },
    },
    description: { en: "Image operation", zh: "图片操作" },
  },
};

const IMAGE_USAGE_EXAMPLES = [
  { label: "generate one image", facts: { image_count: 1, operation: "generate" } },
  { label: "edit one image", facts: { image_count: 1, operation: "edit" } },
];

const VIDEO_USAGE_SCHEMA = {
  video_count: {
    type: "number",
    unit: "count",
    unitLabel: { en: "video", zh: "条" },
    description: { en: "Video generation unit price", zh: "视频生成单价" },
  },
  seconds: {
    type: "number",
    unit: "second",
    description: { en: "Video duration unit price", zh: "视频时长单价" },
  },
  task_type: {
    enum: ["generate", "draft", "finalize", "upscale", "edit", "extend"],
    enumLabels: {
      generate: { en: "Generate video", zh: "生成视频" },
      draft: { en: "Draft video", zh: "生成样片" },
      finalize: { en: "Finalize video", zh: "成片渲染" },
      upscale: { en: "Upscale video", zh: "视频超分" },
      edit: { en: "Edit video", zh: "编辑视频" },
      extend: { en: "Extend video", zh: "扩展视频" },
    },
    description: { en: "Video task type", zh: "视频任务类型" },
  },
};

const VIDEO_USAGE_EXAMPLES = [
  { label: "5s video generation", facts: { video_count: 1, seconds: 5, task_type: "generate" } },
  { label: "10s video edit", facts: { video_count: 1, seconds: 10, task_type: "edit" } },
];

const AUDIO_TTS_USAGE_SCHEMA = {
  text_units: {
    type: "number",
    unit: "count",
    unitLabel: { en: "1k chars", zh: "千字" },
    description: { en: "Speech synthesis unit price", zh: "语音合成单价" },
  },
};

const AUDIO_TTS_USAGE_EXAMPLES = [
  { label: "1k character speech synthesis", facts: { text_units: 1 } },
];

const AUDIO_GEN_USAGE_SCHEMA = {
  audio_count: {
    type: "number",
    unit: "count",
    unitLabel: { en: "audio", zh: "次" },
    description: { en: "Audio generation unit price", zh: "音频生成单价" },
  },
};

const AUDIO_GEN_USAGE_EXAMPLES = [
  { label: "generate one audio track", facts: { audio_count: 1 } },
];

export const meta = {
  apiVersion: 1,
  key: "aigas-connect",
  name: "AIGAS",
  description: {
    en: "AIGAS image, video, and audio generation",
    zh: "AIGAS 图片、视频与音频生成",
  },
  version: "1.0.0",
  author: { name: "Wischoicer" },
  baseUrl: "https://aigasapi.com",
  allowedHosts: ["aigasapi.com", "oss.aigasapi.com"],
  models: IMAGE_MODELS.concat(VIDEO_MODELS, AUDIO_TTS_MODELS, AUDIO_GEN_MODELS, TEXT_OVERLAP_MODELS),
  fetchMode: "per_task",
  relay: [
    { incoming_path: "/v1/models", upstream_path: "/v1/models" },
  ],
  protocols: [
    { name: "openai_video", models: VIDEO_MODELS },
  ],
  usageSchema: IMAGE_USAGE_SCHEMA,
  usageExamples: IMAGE_USAGE_EXAMPLES,
  usageProfiles: [
    { models: IMAGE_MODELS, schema: IMAGE_USAGE_SCHEMA, examples: IMAGE_USAGE_EXAMPLES },
    { models: VIDEO_MODELS, schema: VIDEO_USAGE_SCHEMA, examples: VIDEO_USAGE_EXAMPLES },
    { models: AUDIO_TTS_MODELS, schema: AUDIO_TTS_USAGE_SCHEMA, examples: AUDIO_TTS_USAGE_EXAMPLES },
    { models: AUDIO_GEN_MODELS, schema: AUDIO_GEN_USAGE_SCHEMA, examples: AUDIO_GEN_USAGE_EXAMPLES },
    { models: TEXT_OVERLAP_MODELS, schema: IMAGE_USAGE_SCHEMA, examples: IMAGE_USAGE_EXAMPLES },
  ],
  imageCapabilities: {
    supported_operations: ["generate", "edit"],
    supported_aspect_ratios: ["1:1", "3:2", "2:3", "16:9", "9:16", "4:3", "3:4"],
    default_size: "1024x1024",
    default_size_by_model: {
      "gpt-image-2.5-flare": "3840x2160",
      "gpt-image-2.5-sunburst": "3840x2160",
      "gpt-image-2pro-4k": "3840x2160",
    },
  },
};

const ASPECT_SIZES = {
  "1:1": "1024x1024",
  "3:2": "1536x1024",
  "2:3": "1024x1536",
  "16:9": "1536x864",
  "9:16": "864x1536",
  "4:3": "1440x1088",
  "3:4": "1088x1440",
};

const ASPECT_RATIOS = {
  "1:1": true, "3:2": true, "2:3": true, "16:9": true, "9:16": true,
  "4:3": true, "3:4": true, "4:1": true, "1:4": true, "8:1": true,
  "1:8": true, "21:9": true, "9:21": true, "5:4": true, "4:5": true,
};

const VIDEO_TASK_TYPES = ["generate", "draft", "finalize", "upscale", "edit", "extend"];
const MAX_IMAGE_N = 128;
const MAX_VIDEO_DURATION_SECONDS = 3600;
const DEFAULT_VIDEO_DURATION_SECONDS = 5;
const MAX_TTS_CHARS = 10000;
const URL_LIMIT = 4096;

function trimmed(value) {
  return typeof value === "string" ? value.trim() : "";
}

function baseURL(value) {
  return (trimmed(value) || meta.baseUrl).replace(/\/+$/, "");
}

function objectValue(value) {
  return value && typeof value === "object" && !Array.isArray(value) ? value : {};
}

function validHTTPURL(value) {
  const url = trimmed(value);
  if (!url || url.length > URL_LIMIT || /\s/.test(url)) return "";
  return /^https?:\/\/\S+$/i.test(url) ? url : "";
}

function upstreamModelName(ctx) {
  const upstream = trimmed(ctx.upstreamModel);
  const origin = trimmed(ctx.model);
  return upstream === "" || upstream === origin ? origin : upstream;
}

function modalityForModel(model) {
  if (IMAGE_MODEL_SET.has(model)) return "image";
  if (VIDEO_MODEL_SET.has(model)) return "video";
  if (AUDIO_TTS_MODEL_SET.has(model)) return "audio_tts";
  if (AUDIO_GEN_MODEL_SET.has(model)) return "audio_gen";
  return "";
}

function kindFromModality(modality) {
  if (modality === "image") return "image";
  if (modality === "video") return "video";
  if (modality === "audio_tts" || modality === "audio_gen") return "audio";
  return "";
}

function resolveKindForContext(ctx) {
  const stateKind = trimmed(objectValue(ctx.state).kind);
  if (stateKind === "image" || stateKind === "video" || stateKind === "audio") return stateKind;
  const dataKind = trimmed(objectValue(ctx.data).kind);
  if (dataKind === "image" || dataKind === "video" || dataKind === "audio") return dataKind;
  const byModel = kindFromModality(modalityForModel(upstreamModelName(ctx)) || modalityForModel(trimmed(ctx.model)));
  if (byModel) return byModel;
  const action = trimmed(ctx.action);
  if (action === "generate" || action === "edit") return "image";
  if (action === "audio_generate") return "audio";
  return "video";
}

function outTaskID(ctx) {
  // new-api's public task id uses the reserved task_ prefix, while AIGAS
  // forbids that exact prefix for caller-supplied out_task_id. Keep the id
  // stable per attempt and unique across accounts by dropping only the prefix.
  const id = trimmed(ctx.publicTaskId);
  if (!id) return "";
  const safe = id.startsWith("task_") ? "wis_" + id.slice(5) : id;
  return safe.length <= 64 ? safe : "";
}

function parseBoundedInt(raw, min, max, fieldName) {
  const num = typeof raw === "string" && raw.trim() !== "" ? Number(raw) : Number(raw);
  if (!Number.isFinite(num) || !Number.isInteger(num) || num < min || num > max) {
    throw new Error(fieldName + " must be an integer between " + min + " and " + max);
  }
  return num;
}

function parseBooleanField(raw, fieldName) {
  if (typeof raw === "boolean") return raw;
  if (raw === "true") return true;
  if (raw === "false") return false;
  throw new Error(fieldName + " must be a boolean");
}

function extractImageURLs(rawImages, operation) {
  if (rawImages === undefined || rawImages === null) return [];
  let declared = rawImages;
  if (typeof declared === "string") {
    try {
      declared = JSON.parse(declared);
    } catch (e) {
      throw new Error("images must be a JSON array");
    }
  }
  if (!Array.isArray(declared)) throw new Error("images must be an array");
  if (declared.length === 0) return [];
  if (operation !== "edit") throw new Error("images are only supported for edit");
  if (declared.length > 16) throw new Error("images must contain between 1 and 16 entries");
  const urls = [];
  for (const entry of declared) {
    // CW multipart enrichment preserves image_url alongside __fileRef; prefer
    // the public HTTP(S) URL because AIGAS takes URL strings directly.
    let candidate = "";
    if (typeof entry === "string") {
      candidate = validHTTPURL(entry);
    } else if (entry && typeof entry === "object" && !Array.isArray(entry)) {
      candidate = validHTTPURL(entry.image_url) || validHTTPURL(entry.url);
    }
    if (!candidate) throw new Error("images entry must be a valid http or https URL");
    urls.push(candidate);
  }
  return urls;
}

function buildImageSubmit(ctx, body, model) {
  let operation = trimmed(body.operation);
  if (!operation) {
    const hasImages = body.images !== undefined && body.images !== null && body.images !== "" &&
      (!Array.isArray(body.images) || body.images.length > 0);
    operation = hasImages ? "edit" : "generate";
  }
  if (operation !== "generate" && operation !== "edit") {
    throw new Error("operation must be generate or edit");
  }
  const prompt = trimmed(body.prompt);
  if (!prompt) throw new Error("prompt is required");

  const n = body.n === undefined || body.n === null || body.n === ""
    ? 1
    : parseBoundedInt(body.n, 1, MAX_IMAGE_N, "n");

  const quality = trimmed(body.quality);
  if (body.quality !== undefined && body.quality !== null && quality !== "" &&
    !["standard", "hd", "low", "medium", "high", "auto"].includes(quality)) {
    throw new Error("unsupported quality");
  }

  const style = trimmed(body.style);
  if (body.style !== undefined && body.style !== null && style !== "" &&
    style !== "vivid" && style !== "natural") {
    throw new Error("unsupported style");
  }

  const responseFormat = trimmed(body.response_format);
  if (responseFormat && responseFormat !== "url") {
    throw new Error("unsupported response_format");
  }

  const aspect = trimmed(body.aspect_ratio);
  if (aspect && !ASPECT_RATIOS[aspect]) throw new Error("unsupported aspect_ratio");

  let size = trimmed(body.size);
  if (size && !/^\d{2,5}x\d{2,5}$/.test(size)) throw new Error("size must be WIDTHxHEIGHT");
  if (!size && aspect && ASPECT_SIZES[aspect]) size = ASPECT_SIZES[aspect];

  const images = extractImageURLs(body.images, operation);
  if (operation === "edit" && images.length === 0) {
    throw new Error("images are required for edit");
  }

  const payload = {
    model: model,
    prompt: prompt,
    n: n,
    response_format: "url",
  };
  const outId = outTaskID(ctx);
  if (outId) payload.out_task_id = outId;
  if (size) payload.size = size;
  if (quality === "standard" || quality === "hd") payload.quality = quality;
  if (style) payload.style = style;
  if (body.watermark !== undefined && body.watermark !== null && body.watermark !== "") {
    payload.watermark = parseBooleanField(body.watermark, "watermark");
  }
  if (images.length > 0) payload.images = images;

  return {
    url: baseURL(ctx.baseUrl) + "/v1/images/generations/async",
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json", Authorization: "Bearer " + ctx.apiKey },
    body: payload,
    action: operation,
  };
}

function normalizeVideoRole(raw) {
  const role = trimmed(raw).toLowerCase();
  if (!role || role === "reference" || role === "reference_image") return "reference";
  if (role === "first_frame" || role === "last_frame") return role;
  throw new Error("unsupported reference role: " + role);
}

function validateVideoReferences(rawRefs, taskType) {
  if (!Array.isArray(rawRefs)) throw new Error("references must be an array");
  let firstFrameCount = 0;
  let lastFrameCount = 0;
  let refImageCount = 0;
  const out = [];
  for (const item of rawRefs) {
    const ref = objectValue(item);
    const type = trimmed(ref.type).toLowerCase();
    if (type !== "image" && type !== "video" && type !== "audio") {
      throw new Error("references[].type must be image, video, or audio");
    }
    const role = normalizeVideoRole(ref.role);
    if ((type === "video" || type === "audio") && role !== "reference") {
      throw new Error(type + " references only support role reference");
    }
    if (type === "image") {
      if (role === "first_frame") firstFrameCount++;
      else if (role === "last_frame") lastFrameCount++;
      else refImageCount++;
    }
    const url = validHTTPURL(ref.url);
    const draftTaskId = trimmed(ref.draft_task_id);
    if (!url && !draftTaskId) {
      throw new Error("references entry requires a valid http or https url or draft_task_id");
    }
    if (draftTaskId && taskType !== "finalize") {
      throw new Error("draft_task_id is only supported for finalize");
    }
    const normalized = { type: type, role: role };
    if (url) normalized.url = url;
    if (draftTaskId) normalized.draft_task_id = draftTaskId;
    const name = trimmed(ref.name);
    if (name) normalized.name = name;
    out.push(normalized);
  }
  if (firstFrameCount > 1 || lastFrameCount > 1) {
    throw new Error("first_frame and last_frame can each appear at most once");
  }
  if (lastFrameCount > 0 && firstFrameCount === 0) {
    throw new Error("last_frame requires first_frame");
  }
  if ((firstFrameCount > 0 || lastFrameCount > 0) && refImageCount > 0) {
    throw new Error("first_frame/last_frame cannot be mixed with reference images");
  }
  return out;
}

function collectCompatVideoReferences(body) {
  const refs = [];
  const seen = new Set();
  const pushRef = function (type, role, rawUrl) {
    const url = validHTTPURL(rawUrl);
    if (!url) throw new Error(type + " reference must be a valid http or https URL");
    const key = type + "|" + role + "|" + url;
    if (seen.has(key)) return;
    seen.add(key);
    refs.push({ type: type, role: role, url: url });
  };

  // CW videoclone Seedance path packs reference images in metadata.content.
  const metadata = objectValue(body.metadata);
  if (Array.isArray(metadata.content) && metadata.content.length > 0) {
    for (const item of metadata.content) {
      const entry = objectValue(item);
      const itemType = trimmed(entry.type).toLowerCase();
      if (itemType === "text") continue;
      if (itemType === "video_url" || itemType === "video") {
        pushRef("video", "reference", objectValue(entry.video_url).url || entry.url);
        continue;
      }
      if (itemType === "audio_url" || itemType === "audio") {
        pushRef("audio", "reference", objectValue(entry.audio_url).url || entry.url);
        continue;
      }
      const imageUrl = objectValue(entry.image_url).url || entry.image_url || entry.url;
      if (imageUrl) {
        pushRef("image", normalizeVideoRole(entry.role), imageUrl);
      }
    }
    return refs;
  }

  const listSpecs = [
    { field: "images", type: "image" },
    { field: "videos", type: "video" },
    { field: "audios", type: "audio" },
  ];
  let hadTypedList = false;
  for (const spec of listSpecs) {
    if (body[spec.field] === undefined || body[spec.field] === null) continue;
    hadTypedList = true;
    const arr = body[spec.field];
    if (!Array.isArray(arr)) throw new Error(spec.field + " must be an array");
    for (const item of arr) {
      const url = typeof item === "string"
        ? item
        : (objectValue(item).url || objectValue(item).image_url);
      pushRef(spec.type, "reference", url);
    }
  }
  if (hadTypedList) return refs;

  // CW videoclone generic path mirrors the same reference image across
  // image, input_reference, and input.media; take the first valid URL.
  const singleUrl = validHTTPURL(body.image) ||
    validHTTPURL(body.input_reference) ||
    validHTTPURL(objectValue(body.input).media);
  if (singleUrl) {
    pushRef("image", "reference", singleUrl);
  }
  return refs;
}

function resolveVideoDuration(body) {
  const raw = body.duration !== undefined && body.duration !== null && body.duration !== ""
    ? body.duration
    : body.seconds;
  if (raw === undefined || raw === null || raw === "") return undefined;
  return parseBoundedInt(raw, 1, MAX_VIDEO_DURATION_SECONDS, "duration");
}

function buildVideoSubmit(ctx, body, model) {
  const taskType = trimmed(body.task_type) || "generate";
  if (!VIDEO_TASK_TYPES.includes(taskType)) {
    throw new Error("unsupported task_type: " + taskType);
  }
  const direction = trimmed(body.direction);
  if (direction) {
    if (taskType !== "extend") throw new Error("direction is only supported when task_type is extend");
    if (direction !== "before" && direction !== "after") throw new Error("direction must be before or after");
  }
  const prompt = trimmed(body.prompt);
  if (!prompt && taskType !== "finalize" && taskType !== "upscale") {
    throw new Error("prompt is required");
  }

  const hasRefs = body.references !== undefined && body.references !== null;
  const hasCompatLists = body.images !== undefined || body.videos !== undefined || body.audios !== undefined;
  if (hasRefs && hasCompatLists) {
    throw new Error("references cannot be combined with images, videos, or audios");
  }
  const references = hasRefs
    ? validateVideoReferences(body.references, taskType)
    : collectCompatVideoReferences(body);

  const duration = resolveVideoDuration(body);
  const aspectRatio = trimmed(body.aspect_ratio) || trimmed(body.ratio);
  const resolution = trimmed(body.resolution);
  const size = trimmed(body.size);
  if (size && !/^\d{2,5}x\d{2,5}$/.test(size)) throw new Error("size must be WIDTHxHEIGHT");

  const payload = { model: model };
  if (taskType !== "generate") payload.task_type = taskType;
  if (direction) payload.direction = direction;
  if (prompt) payload.prompt = prompt;
  const outId = outTaskID(ctx);
  if (outId) payload.out_task_id = outId;
  if (duration !== undefined) payload.duration = duration;
  if (aspectRatio) payload.aspect_ratio = aspectRatio;
  if (resolution) payload.resolution = resolution;
  if (size) payload.size = size;
  if (references.length > 0) payload.references = references;
  if (body.watermark !== undefined && body.watermark !== null && body.watermark !== "") {
    payload.watermark = parseBooleanField(body.watermark, "watermark");
  }
  const metadata = objectValue(body.metadata);
  const rawReturnLastFrame = body.return_last_frame !== undefined && body.return_last_frame !== null && body.return_last_frame !== ""
    ? body.return_last_frame
    : metadata.return_last_frame;
  if (rawReturnLastFrame !== undefined && rawReturnLastFrame !== null && rawReturnLastFrame !== "") {
    payload.return_last_frame = parseBooleanField(rawReturnLastFrame, "return_last_frame");
  }

  return {
    url: baseURL(ctx.baseUrl) + "/v1/videos",
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json", Authorization: "Bearer " + ctx.apiKey },
    body: payload,
    action: references.length > 0 ? "image_to_video" : "text_to_video",
  };
}

function validateAudioReferences(rawRefs) {
  if (rawRefs === undefined || rawRefs === null) return [];
  if (!Array.isArray(rawRefs)) throw new Error("references must be an array");
  let imageCount = 0;
  let videoCount = 0;
  let audioCount = 0;
  const out = [];
  for (const item of rawRefs) {
    const ref = objectValue(item);
    const type = trimmed(ref.type).toLowerCase();
    if (type !== "image" && type !== "video" && type !== "audio") {
      throw new Error("references[].type must be image, video, or audio");
    }
    const role = trimmed(ref.role) || "reference";
    if (role !== "reference") throw new Error("audio references only support role reference");
    const url = validHTTPURL(ref.url);
    if (!url) throw new Error("references[].url must be a valid http or https URL");
    if (type === "image") imageCount++;
    else if (type === "video") videoCount++;
    else audioCount++;
    out.push({ type: type, role: "reference", url: url });
  }
  if (imageCount > 1) throw new Error("seed-audio-1.5 accepts at most 1 image reference");
  if (imageCount > 0 && (videoCount > 0 || audioCount > 0)) {
    throw new Error("image reference cannot be combined with video or audio references");
  }
  if (videoCount > 1) throw new Error("seed-audio-1.5 accepts at most 1 video reference");
  if (audioCount > 6) throw new Error("seed-audio-1.5 accepts at most 6 audio references");
  return out;
}

function buildAudioSubmit(ctx, body, model, modality) {
  const prompt = trimmed(body.prompt);
  if (!prompt) throw new Error("prompt is required");
  const payload = { model: model, prompt: prompt };
  const outId = outTaskID(ctx);
  if (outId) payload.out_task_id = outId;

  if (modality === "audio_tts") {
    const charCount = Array.from(prompt).length;
    if (charCount > MAX_TTS_CHARS) {
      throw new Error("prompt must be at most " + MAX_TTS_CHARS + " Unicode characters");
    }
    const voiceId = trimmed(body.voice_id);
    if (!voiceId) throw new Error("voice_id is required for " + model);
    payload.voice_id = voiceId;
  } else {
    const refs = validateAudioReferences(body.references);
    if (refs.length > 0) payload.references = refs;
  }

  return {
    url: baseURL(ctx.baseUrl) + "/v1/audio/generations",
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json", Authorization: "Bearer " + ctx.apiKey },
    body: payload,
    action: "audio_generate",
  };
}

export function buildSubmitRequest(ctx) {
  const body = objectValue(ctx.requestBody);
  if (!ctx.model || body.model !== ctx.model) {
    throw new Error("request model does not match the pinned model");
  }
  const model = upstreamModelName(ctx);
  const origin = trimmed(ctx.model);
  if (TEXT_OVERLAP_MODEL_SET.has(origin) || TEXT_OVERLAP_MODEL_SET.has(model)) {
    throw new Error("text model " + origin + " must use a text channel, not an image/video task");
  }
  const modality = modalityForModel(model) || modalityForModel(origin);
  if (modality === "image") return buildImageSubmit(ctx, body, model);
  if (modality === "video") return buildVideoSubmit(ctx, body, model);
  if (modality === "audio_tts" || modality === "audio_gen") return buildAudioSubmit(ctx, body, model, modality);
  throw new Error("unsupported model: " + model);
}

export function parseSubmitResponse(ctx, response) {
  const body = objectValue(response.body);
  const model = upstreamModelName(ctx);
  const kind = resolveKindForContext(ctx);
  const taskID = trimmed(body.task_id) || trimmed(body.id);
  if (!taskID) throw new Error("missing task_id");
  if (body.task_id && body.id && trimmed(body.task_id) !== trimmed(body.id)) {
    throw new Error("conflicting task ids");
  }
  const status = trimmed(body.status).toLowerCase();
  if (status && !["queued", "waiting", "submitted", "running", "in_progress", "completed", "succeeded"].includes(status)) {
    const errMsg = trimmed(body.fail_reason) || trimmed(objectValue(body.error).message) || status;
    throw new Error("upstream rejected the submission: " + errMsg);
  }
  return {
    taskId: taskID,
    taskData: { model: model, kind: kind },
    state: { kind: kind },
  };
}

export function extractUsage(ctx) {
  if (ctx.usagePurpose === "billing_ratios") return null;
  const body = objectValue(ctx.requestBody);
  const model = upstreamModelName(ctx);
  if (TEXT_OVERLAP_MODEL_SET.has(trimmed(ctx.model)) || TEXT_OVERLAP_MODEL_SET.has(model)) {
    return null;
  }
  const modality = modalityForModel(model) || modalityForModel(trimmed(ctx.model));
  if (modality === "image") {
    let operation = trimmed(body.operation);
    if (!operation) {
      const hasImages = body.images !== undefined && body.images !== null && body.images !== "" &&
        (!Array.isArray(body.images) || body.images.length > 0);
      operation = hasImages ? "edit" : "generate";
    }
    const n = body.n === undefined || body.n === null || body.n === ""
      ? 1
      : parseBoundedInt(body.n, 1, MAX_IMAGE_N, "n");
    return { image_count: n, operation: operation === "edit" ? "edit" : "generate" };
  }
  if (modality === "video") {
    const taskType = trimmed(body.task_type) || "generate";
    const duration = resolveVideoDuration(body);
    return {
      video_count: 1,
      seconds: duration !== undefined ? duration : DEFAULT_VIDEO_DURATION_SECONDS,
      task_type: VIDEO_TASK_TYPES.includes(taskType) ? taskType : "generate",
    };
  }
  if (modality === "audio_tts") {
    const prompt = trimmed(body.prompt);
    const units = Math.max(1, Math.min(10, Math.ceil(Array.from(prompt).length / 1000)));
    return { text_units: units };
  }
  if (modality === "audio_gen") {
    return { audio_count: 1 };
  }
  return null;
}

// Count actual image payloads per billing rules: never trust array length blindly.
function countImagePayloads(body) {
  const dataObj = objectValue(body.data);
  const entries = dataObj.data;
  if (Array.isArray(entries)) {
    let urlCount = 0;
    let b64Count = 0;
    for (const item of entries) {
      const entry = objectValue(item);
      if (validHTTPURL(entry.url)) urlCount++;
      if (trimmed(entry.b64_json)) b64Count++;
    }
    return Math.max(urlCount, b64Count);
  }
  if (entries && typeof entries === "object") {
    return validHTTPURL(entries.url) || trimmed(entries.b64_json) ? 1 : 0;
  }
  return validHTTPURL(body.result_url) ? 1 : 0;
}

export function extractUsageOnComplete(task, taskResult, body) {
  const kind = resolveKindForContext({
    state: objectValue(task).state,
    data: objectValue(task).data,
    action: objectValue(task).action,
    model: objectValue(objectValue(task).properties).origin_model_name,
    upstreamModel: objectValue(objectValue(task).properties).upstream_model_name,
  });
  if (kind !== "image") return null;
  const count = countImagePayloads(objectValue(body));
  if (!Number.isInteger(count) || count < 1 || count > MAX_IMAGE_N) return null;
  return {
    image_count: count,
    operation: trimmed(objectValue(task).action) === "edit" ? "edit" : "generate",
  };
}

export function buildQueryRequest(ctx) {
  const kind = resolveKindForContext(ctx);
  let path = "/v1/videos/";
  if (kind === "image") path = "/v1/images/generations/";
  else if (kind === "audio") path = "/v1/audio/generations/";
  return {
    url: baseURL(ctx.baseUrl) + path + encodeURIComponent(ctx.taskId),
    method: "GET",
    headers: { Accept: "application/json", Authorization: "Bearer " + ctx.apiKey },
  };
}

function normalizeProgress(raw) {
  if (typeof raw === "number" && Number.isFinite(raw)) {
    const clamped = Math.max(0, Math.min(100, Math.round(raw)));
    return clamped + "%";
  }
  const text = trimmed(raw);
  if (!text) return "";
  const num = Number(text.replace(/%$/, ""));
  if (Number.isFinite(num)) {
    const clamped = Math.max(0, Math.min(100, Math.round(num)));
    return clamped + "%";
  }
  return "";
}

function extractResultImageURLs(body) {
  const urls = [];
  const dataEntries = objectValue(body.data).data;
  if (Array.isArray(dataEntries)) {
    for (const item of dataEntries) {
      const url = validHTTPURL(objectValue(item).url);
      if (url) urls.push(url);
    }
  } else if (dataEntries && typeof dataEntries === "object") {
    const url = validHTTPURL(dataEntries.url);
    if (url) urls.push(url);
  }
  if (urls.length === 0) {
    const fallback = validHTTPURL(body.result_url);
    if (fallback) urls.push(fallback);
  }
  return urls;
}

export function parseTaskResult(ctx, body) {
  const payload = objectValue(body);
  const kind = resolveKindForContext(ctx);
  const status = trimmed(payload.status).toLowerCase();
  if (!status) return { status: "UNKNOWN" };

  if (["queued", "waiting", "submitted"].includes(status)) {
    const result = { status: "QUEUED" };
    const progress = normalizeProgress(payload.progress);
    if (progress) result.progress = progress;
    return result;
  }
  if (["running", "in_progress"].includes(status)) {
    const result = { status: "IN_PROGRESS" };
    const progress = normalizeProgress(payload.progress);
    if (progress) result.progress = progress;
    return result;
  }
  if (["failed", "cancelled", "canceled"].includes(status)) {
    const reason = trimmed(payload.fail_reason) ||
      trimmed(objectValue(payload.error).message) ||
      kind + " task failed";
    return { status: "FAILURE", progress: "100%", reason: reason };
  }
  if (["completed", "succeeded"].includes(status)) {
    if (kind === "image") {
      const urls = extractResultImageURLs(payload);
      if (urls.length === 0) {
        return { status: "UNKNOWN", reason: "completed task must contain at least one image" };
      }
      // Persist validated image URLs in plugin state so they survive
      // ProjectTaskPluginImageData's field whitelist on task.Data.
      return {
        status: "SUCCESS",
        progress: "100%",
        url: urls[0],
        state: { kind: "image", urls: urls },
      };
    }
    if (kind === "video") {
      const metadata = objectValue(payload.metadata);
      const url = validHTTPURL(metadata.url) || validHTTPURL(payload.url);
      if (!url) {
        return { status: "UNKNOWN", reason: "completed video task must contain a result url" };
      }
      const state = { kind: "video", url: url };
      const lastFrameUrl = validHTTPURL(metadata.last_frame_url);
      if (lastFrameUrl) state.lastFrameUrl = lastFrameUrl;
      return { status: "SUCCESS", progress: "100%", url: url, state: state };
    }
    if (kind === "audio") {
      const url = validHTTPURL(payload.url);
      if (!url) {
        return { status: "UNKNOWN", reason: "completed audio task must contain a result url" };
      }
      return {
        status: "SUCCESS",
        progress: "100%",
        url: url,
        state: { kind: "audio", url: url },
      };
    }
  }
  return { status: "UNKNOWN", reason: "unrecognized status: " + status };
}

function artifactImageURLs(source) {
  const state = objectValue(source.state);
  if (Array.isArray(state.urls) && state.urls.length > 0) {
    return state.urls.map(validHTTPURL).filter(Boolean);
  }
  return extractResultImageURLs(objectValue(source.data));
}

function imageArtifactKey(index) {
  return index === 0 ? "image" : "image-" + (index + 1);
}

function imageArtifactIndex(key) {
  if (key === "image") return 0;
  const match = /^image-([1-9]\d{0,2})$/.exec(key || "");
  return match ? Number(match[1]) - 1 : -1;
}

export function listArtifacts(task) {
  if (objectValue(task).status !== "SUCCESS") return [];
  const kind = resolveKindForContext(task);
  const state = objectValue(task.state);
  const data = objectValue(task.data);

  if (kind === "image") {
    return artifactImageURLs(task).map(function (_, index) {
      return { key: imageArtifactKey(index), type: "image" };
    });
  }
  if (kind === "video") {
    const out = [];
    const videoUrl = validHTTPURL(state.url) || validHTTPURL(objectValue(data.metadata).url) || validHTTPURL(data.url);
    if (videoUrl) out.push({ key: "video", type: "video" });
    const lastFrameUrl = validHTTPURL(state.lastFrameUrl) || validHTTPURL(objectValue(data.metadata).last_frame_url);
    if (lastFrameUrl) out.push({ key: "last-frame", type: "image" });
    return out;
  }
  if (kind === "audio") {
    const audioUrl = validHTTPURL(state.url) || validHTTPURL(data.url);
    return audioUrl ? [{ key: "audio", type: "audio" }] : [];
  }
  return [];
}

export function buildContentRequest(ctx) {
  const kind = resolveKindForContext(ctx);
  const state = objectValue(ctx.state);
  const data = objectValue(ctx.data);
  const method = (ctx.clientRequest && ctx.clientRequest.method) || "GET";

  if (kind === "image") {
    const index = imageArtifactIndex(ctx.artifactKey);
    const urls = artifactImageURLs(ctx);
    if (index < 0 || !urls[index]) throw new Error("artifact_not_found");
    return { url: urls[index], method: method, credentialless: true };
  }
  if (kind === "video") {
    if (ctx.artifactKey === "video") {
      const url = validHTTPURL(state.url) || validHTTPURL(objectValue(data.metadata).url) || validHTTPURL(data.url);
      if (!url) throw new Error("artifact_not_found");
      return { url: url, method: method, credentialless: true };
    }
    if (ctx.artifactKey === "last-frame") {
      const url = validHTTPURL(state.lastFrameUrl) || validHTTPURL(objectValue(data.metadata).last_frame_url);
      if (!url) throw new Error("artifact_not_found");
      return { url: url, method: method, credentialless: true };
    }
    throw new Error("artifact_not_found");
  }
  if (kind === "audio") {
    if (ctx.artifactKey !== "audio") throw new Error("artifact_not_found");
    const url = validHTTPURL(state.url) || validHTTPURL(data.url);
    if (!url) throw new Error("artifact_not_found");
    return { url: url, method: method, credentialless: true };
  }
  throw new Error("artifact_not_found");
}

function hasVideoReference(req) {
  if (Array.isArray(req.references) && req.references.length > 0) return true;
  if (Array.isArray(req.images) && req.images.length > 0) return true;
  if (Array.isArray(req.videos) && req.videos.length > 0) return true;
  if (Array.isArray(req.audios) && req.audios.length > 0) return true;
  const metaContent = objectValue(req.metadata).content;
  if (Array.isArray(metaContent) && metaContent.length > 0) return true;
  return Boolean(trimmed(req.image) || trimmed(req.input_reference) || trimmed(objectValue(req.input).media));
}

export const protocols = {
  openai_video: {
    decodeRequest: function (ctx) {
      if (TEXT_OVERLAP_MODEL_SET.has(trimmed(ctx.model))) {
        throw new Error("text model " + ctx.model + " must use a text channel, not an image/video task");
      }
      if (!ctx.body || (ctx.body.kind !== "json" && ctx.body.kind !== "multipart")) {
        throw new Error("JSON or multipart body required");
      }
      if (ctx.body.kind === "json") {
        if (!ctx.body.value || Array.isArray(ctx.body.value)) throw new Error("JSON object required");
        const req = ctx.body.value;
        resolveVideoDuration(req);
        return {
          kind: "submit",
          model: ctx.model,
          action: hasVideoReference(req) ? "image_to_video" : "text_to_video",
          requestBody: Object.assign({}, req, { model: ctx.model }),
        };
      }
      if (Array.isArray(ctx.body.files) && ctx.body.files.length > 0) {
        throw new Error("AIGAS video API requires public HTTP(S) reference URLs rather than uploaded files");
      }
      const fields = ctx.body.fields || {};
      const req = {};
      for (const name of Object.keys(fields)) {
        const values = fields[name] || [];
        if (values.length > 1) throw new Error(name + " must be provided once");
        req[name] = values[0];
      }
      if (req.metadata !== undefined) {
        let parsed;
        try {
          parsed = JSON.parse(req.metadata);
        } catch (e) {
          throw new Error("metadata must be a JSON object string");
        }
        if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
          throw new Error("metadata must be a JSON object string");
        }
        req.metadata = parsed;
      }
      if (req.references !== undefined) {
        let parsed;
        try {
          parsed = JSON.parse(req.references);
        } catch (e) {
          throw new Error("references must be a JSON array string");
        }
        if (!Array.isArray(parsed)) throw new Error("references must be a JSON array string");
        req.references = parsed;
      }
      const duration = resolveVideoDuration(req);
      if (duration !== undefined) req.duration = duration;
      return {
        kind: "submit",
        model: ctx.model,
        action: hasVideoReference(req) ? "image_to_video" : "text_to_video",
        requestBody: Object.assign({}, req, { model: ctx.model }),
      };
    },
    render: function (_ctx, task) {
      const data = objectValue(task.data);
      const state = objectValue(task.state);
      const statuses = {
        NOT_START: "queued",
        SUBMITTED: "queued",
        QUEUED: "queued",
        IN_PROGRESS: "in_progress",
        SUCCESS: "completed",
        FAILURE: "failed",
      };
      const progressNum = Number(String(task.progress || "0").replace("%", ""));
      const output = {
        id: task.task_id,
        object: "video",
        model: objectValue(task.properties).origin_model_name || trimmed(data.model),
        status: statuses[task.status] || "unknown",
        progress: Number.isFinite(progressNum) ? Math.max(0, Math.min(100, Math.round(progressNum))) : 0,
        created_at: Number(task.created_at || 0),
      };
      if (task.status === "SUCCESS" || task.status === "FAILURE") {
        const completedAt = Number(data.completed_at || task.finished_at || task.updated_at || 0);
        if (completedAt > 0) output.completed_at = completedAt;
      }
      const lastFrameUrl = validHTTPURL(state.lastFrameUrl) || validHTTPURL(objectValue(data.metadata).last_frame_url);
      if (lastFrameUrl) {
        output.metadata = { last_frame_url: lastFrameUrl };
      }
      if (task.status === "FAILURE") {
        const upstreamError = objectValue(data.error);
        output.error = {
          code: trimmed(upstreamError.code) || "video_generation_failed",
          message: trimmed(upstreamError.message) || trimmed(task.fail_reason) || "The video generation task failed.",
        };
      }
      return output;
    },
  },
};
