export const meta = {
  apiVersion: 1,
  key: "apinebula-connect",
  name: "ApiNebula",
  description: {
    en: "ApiNebula image generation and editing",
    zh: "ApiNebula 图片生成与编辑",
  },
  version: "2.2.0",
  author: { name: "Wischoicer" },
  baseUrl: "https://apinebula.cc",
  // Provider channels may fetch models and relay synchronous images from the
  // image host; task submissions use the channel's own base URL.
  allowedHosts: ["apinebula.cc", "img-api.apinebula.cc"],
  models: [
    "gpt-image-2.6",
    "gpt-image-2.5-flare", "gpt-image-2.5-sunburst",
    "gpt-image-2.6-flare", "gpt-image-2.6-sunburst",
    "gemini-2.5-flash-image", "gemini-3-pro-image-preview", "gemini-3.1-flash-image",
    "gemini-3.1-flash-lite-image", "gemini-nano-banana-2.1", "gemini-nano-banana-3",
  ],
  fetchMode: "per_task",
  relay: [
    { incoming_path: "/v1/models", upstream_path: "/v1/models" },
    { incoming_path: "/v1/images/generations", upstream_path: "/v1/images/generations", pass_through_body_enabled: true },
    { incoming_path: "/v1/images/edits", upstream_path: "/v1/images/edits", pass_through_body_enabled: true },
    { incoming_path: "/v1beta/models/{model}:generateContent", upstream_path: "/v1beta/models/{model}:generateContent", pass_through_body_enabled: true },
  ],
  usageSchema: {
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
  },
  imageCapabilities: {
    supported_operations: ["generate", "edit"],
    supported_aspect_ratios: ["1:1", "3:2", "2:3", "16:9", "9:16", "4:3", "3:4"],
    default_size: "1024x1024",
    default_size_by_model: {
      "gpt-image-2.5-flare": "3840x2160", "gpt-image-2.5-sunburst": "3840x2160",
      "gpt-image-2.6-flare": "3840x2160", "gpt-image-2.6-sunburst": "3840x2160",
    },    synchronous_models: [
      "gemini-2.5-flash-image", "gemini-3-pro-image-preview", "gemini-3.1-flash-image",
      "gemini-3.1-flash-lite-image", "gemini-nano-banana-2.1", "gemini-nano-banana-3",
    ],
  },
  usageExamples: [
    { label: "generate one image", facts: { image_count: 1, operation: "generate" } },
    { label: "edit one image", facts: { image_count: 1, operation: "edit" } },
  ],
};

function trimmed(value) {
  return typeof value === "string" ? value.trim() : "";
}

function baseURL(value) {
  const url = trimmed(value).replace(/\/+$/, "");
  if (!/^https?:\/\/[^/\s?#]+(?:[/?#]|$)/i.test(url)) throw new Error("base URL must use http or https");
  return url;
}

function objectValue(value) {
  return value && typeof value === "object" && !Array.isArray(value) ? value : {};
}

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
  "1:1": "1:1", "3:2": "3:2", "2:3": "2:3", "16:9": "16:9", "9:16": "9:16",
  "4:3": "4:3", "3:4": "3:4", "4:1": "4:1", "1:4": "1:4", "8:1": "8:1", "1:8": "1:8",
  "21:9": "21:9", "9:21": "9:21", "5:4": "5:4", "4:5": "4:5",
};

function isGemini(model) {
  return model.startsWith("gemini-");
}

function isFourK(model) {
  return model.startsWith("gpt-image-") && /-(flare|sunburst)$/.test(model);
}

// The channel's model_mapping decides the vendor model. A missing mapping
// leaves upstreamModel equal to the public model; never invent one here.
function upstreamModelName(ctx) {
  const upstream = trimmed(ctx.upstreamModel);
  return upstream === "" || upstream === trimmed(ctx.model) ? trimmed(ctx.model) : upstream;
}

function validateRequest(body) {
  const operation = body.operation;
  if (operation !== "generate" && operation !== "edit") throw new Error("operation must be generate or edit");
  if (!trimmed(body.prompt)) throw new Error("prompt is required");
  if (body.n !== undefined) throw new Error("one submission generates one image; n is not supported");
  const quality = trimmed(body.quality);
  if (body.quality !== undefined && !["standard", "hd", "low", "medium", "high", "auto"].includes(quality)) throw new Error("unsupported quality");
  const aspect = trimmed(body.aspect_ratio);
  if (aspect && !ASPECT_RATIOS[aspect]) throw new Error("unsupported aspect_ratio");
  const size = trimmed(body.size);
  if (size && !/^\d{2,5}x\d{2,5}$/.test(size)) throw new Error("size must be WIDTHxHEIGHT");
  return { operation: operation, prompt: trimmed(body.prompt), quality: quality, aspect: aspect, size: size };
}

// Edit inputs arrive as requestBody.images entries and multipart files in
// ctx.files. A multipart text field arrives as a JSON string, so decode it
// before reading the entries. A FileReference.ref is
// request_file:<field>[#<index>]; the host replaces that placeholder with the
// file bytes. A dataUrl entry carries the same bytes inline for callers that do
// not upload a file part. A reference is used once, whether it came from an
// images entry or from ctx.files.
function editImages(body, ctx, gemini) {
  const files = Array.isArray(ctx.files) ? ctx.files : [];
  const fileRefs = new Set();
  for (const file of files) {
    const ref = trimmed(objectValue(file).ref);
    if (/^request_file:images(?:#\d+)?$/.test(ref)) fileRefs.add(ref);
  }
  if (body.images === undefined && fileRefs.size === 0) return [];
  if (body.operation !== "edit") throw new Error("images are only supported for edit");
  let declared = body.images;
  if (typeof declared === "string") {
    try {
      declared = JSON.parse(declared);
    } catch (e) {
      throw new Error("images must be a JSON array");
    }
  }
  if (!Array.isArray(declared)) throw new Error("images must contain between 1 and 8 entries");
  const entries = [];
  const seen = new Set();
  const addRef = function (ref, mimeType) {
    if (!/^request_file:images(?:#\d+)?$/.test(ref) || !fileRefs.has(ref)) throw new Error("images entry has an invalid file reference");
    if (seen.has(ref)) return;
    seen.add(ref);
    entries.push({ ref: ref, mimeType: mimeType || "image/png", value: "", imageUrl: "" });
  };
  for (const entry of declared) {
    const item = objectValue(entry);
    const ref = trimmed(item.__fileRef);
    if (ref) {
      addRef(ref, trimmed(item.mimeType));
      continue;
    }
    const value = trimmed(item.dataUrl) || trimmed(item.image_url) || trimmed(item.url) || (typeof entry === "string" ? trimmed(entry) : "");
    entries.push({ ref: "", mimeType: trimmed(item.mimeType), value: value, imageUrl: trimmed(item.image_url) || trimmed(item.url) });
  }
  for (const file of files) {
    const ref = trimmed(objectValue(file).ref);
    if (fileRefs.has(ref)) addRef(ref, trimmed(objectValue(file).mimeType));
  }
  if (entries.length < 1 || entries.length > 8) throw new Error("images must contain between 1 and 8 entries");
  return entries.map(function (entry) {
    if (gemini) {
      const match = /^data:image\/[a-z0-9.+-]+;base64,/i.exec(entry.value);
      if (entry.ref) return { mimeType: entry.mimeType || "image/png", placeholder: { __fileRef: entry.ref, encoding: "base64", maxBytes: 20 << 20 } };
      if (!match) throw new Error("Gemini edits require inline image data or an uploaded file");
      return { mimeType: entry.value.slice(5, match[0].indexOf(";")).toLowerCase(), data: entry.value.slice(match[0].length).replace(/\s/g, "") };
    }
    if (entry.ref) return { placeholder: { __fileRef: entry.ref, encoding: "dataUrl", mimeType: entry.mimeType || "image/png", maxBytes: 20 << 20 } };
    if (!/^https?:\/\/\S+$/i.test(entry.value)) throw new Error("images entry must be a valid http or https URL");
    return { url: entry.value };
  });
}

function geminiOutboundBody(request, images) {
  const content = [{ text: request.prompt }];
  for (const image of images) {
    content.push({ inlineData: { mimeType: image.mimeType || "image/png", data: image.placeholder || image.data } });
  }
  const imageConfig = { imageSize: request.quality === "high" ? "2K" : "1K" };
  if (request.aspect) imageConfig.aspectRatio = ASPECT_RATIOS[request.aspect];
  return { contents: [{ role: "user", parts: content }], generationConfig: { responseModalities: ["IMAGE"], imageConfig: imageConfig } };
}

function asyncOutboundBody(request, model, images) {
  const body = { model: model, prompt: request.prompt };
  let size = request.size;
  if (isFourK(model)) {
    size = "3840x2160";
    body.quality = "high";
  } else if (request.aspect && ASPECT_SIZES[request.aspect]) {
    size = ASPECT_SIZES[request.aspect];
  }
  if (size) body.size = size;
  if (request.quality && !isFourK(model)) body.quality = request.quality;
  if (images.length) {
    body.images = images.map(function (image) {
      return { image_url: image.placeholder || image.url };
    });
  }
  return body;
}

function outboundBody(ctx) {
  const body = objectValue(ctx.requestBody);
  const request = validateRequest(body);
  const model = upstreamModelName(ctx);
  if (!model) throw new Error("upstream model mapping is required");
  const gemini = isGemini(model);
  const images = editImages(body, ctx, gemini);
  if (request.operation === "edit" && !images.length) throw new Error("images are required for edit");
  const vendorPath = gemini
    ? "/v1beta/models/" + encodeURIComponent(model) + ":generateContent"
    : "/v1/image-tasks/" + (request.operation === "edit" ? "edits" : "generations");
  return {
    url: baseURL(ctx.baseUrl) + vendorPath,
    body: gemini ? geminiOutboundBody(request, images) : asyncOutboundBody(request, model, images),
    gemini: gemini,
    operation: request.operation,
    model: model,
  };
}

// A native Gemini reply carries the image as inlineData or inline_data. Only
// real payloads count: a text-only reply must fail instead of billing an image.
function geminiImages(body) {
  const images = [];
  for (const candidate of Array.isArray(body.candidates) ? body.candidates : []) {
    const parts = objectValue(objectValue(objectValue(candidate).content)).parts;
    for (const part of Array.isArray(parts) ? parts : []) {
      const inline = objectValue(objectValue(part).inlineData || objectValue(part).inline_data);
      const mime = trimmed(inline.mimeType || inline.mime_type);
      const data = trimmed(inline.data);
      if (data && /^image\/[a-z0-9.+-]+$/i.test(mime)) {
        if (images.length) throw new Error("expected exactly one image");
        images.push("data:" + mime.toLowerCase() + ";base64," + data.replace(/\s/g, ""));
      }
    }
  }
  return images;
}

function imageEntries(task) {
  const data = objectValue(objectValue(task).detail).data;
  return Array.isArray(data) ? data.filter(function (entry) {
    return trimmed(objectValue(entry).download_url);
  }) : [];
}

function artifactKey(index) {
  return index === 0 ? "image" : "image-" + (index + 1);
}

// Task data keeps only the fields polling and artifact retrieval read.
// Everything else from the upstream response (prompt echoes, inline base64 and
// data: URLs, status envelopes) stays out of tasks.data.
const TASK_DATA_URL_LIMIT = 4096;
const TASK_DATA_SCALAR_LIMIT = 256;

function taskDataURL(value) {
  const url = trimmed(value);
  if (!url || url.length > TASK_DATA_URL_LIMIT || /\s/.test(url)) return "";
  return /^https?:\/\/\S+$/i.test(url) ? url : "";
}

function taskDataScalar(value) {
  const text = trimmed(value);
  return text && text.length <= TASK_DATA_SCALAR_LIMIT ? text : "";
}

function minimalTaskData(body, fallbackModel) {
  const source = objectValue(body);
  const data = {};
  const model = taskDataScalar(source.model) || taskDataScalar(fallbackModel);
  if (model) data.model = model;
  const requestId = taskDataScalar(source.requestId);
  if (requestId) data.requestId = requestId;
  if (source.storedImage === true) data.storedImage = true;
  const images = Array.isArray(source.images)
    ? source.images.map(taskDataURL).filter(function (url) { return url; })
    : [];
  if (images.length) data.images = images;
  const entries = imageEntries(source).map(function (entry) {
    const url = taskDataURL(entry.download_url);
    return url ? { download_url: url } : null;
  }).filter(function (entry) { return entry; });
  if (entries.length) data.detail = { data: entries };
  return data;
}

export function buildSubmitRequest(ctx) {
  const body = objectValue(ctx.requestBody);
  if (!ctx.model || body.model !== ctx.model) throw new Error("request model does not match the pinned model");
  const outbound = outboundBody(ctx);
  const descriptor = {
    url: outbound.url,
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json", Authorization: "Bearer " + ctx.apiKey },
    body: outbound.body,
    action: outbound.operation,
  };
  if (outbound.gemini) descriptor.wisSubmitImage = true;
  return descriptor;
}

export function parseSubmitResponse(ctx, response) {
  const body = objectValue(response.body);
  const model = upstreamModelName(ctx);
  if (isGemini(model)) {
    const upstreamError = objectValue(body.error);
    if (upstreamError.message || body.code) {
      throw new Error("upstream rejected the submission: " + (trimmed(upstreamError.message) || trimmed(body.code)));
    }
    const images = geminiImages(body);
    if (!images.length) throw new Error("synchronous image response has no image");
    const taskId = trimmed(ctx.publicTaskId) || trimmed(body.responseId);
    if (!taskId) throw new Error("missing synchronous image response id");
    return {
      taskId: taskId,
      taskData: { storedImage: true, requestId: trimmed(body.responseId), model: model },
      immediate: { status: "SUCCESS", progress: "100%", url: images[0] },
    };
  }
  const taskID = trimmed(body.task_id) || trimmed(body.id);
  if (!taskID) throw new Error("missing task_id");
  if (body.task_id && body.id && trimmed(body.task_id) !== trimmed(body.id)) throw new Error("conflicting task ids");
  const status = trimmed(body.status).toLowerCase();
  if (status && !["queued", "waiting", "submitted", "running", "in_progress", "completed", "succeeded"].includes(status)) {
    throw new Error("upstream rejected the submission: " + (trimmed(objectValue(body.error).message) || status));
  }
  return { taskId: taskID, taskData: minimalTaskData(body, model) };
}

export function extractUsage(ctx) {
  if (ctx.usagePurpose === "billing_ratios") return null;
  const operation = objectValue(ctx.requestBody).operation;
  return { image_count: 1, operation: operation === "edit" ? "edit" : "generate" };
}

export function extractUsageOnComplete() {
  return null;
}

export function buildQueryRequest(ctx) {
  return {
    url: baseURL(ctx.baseUrl) + "/v1/image-tasks/" + encodeURIComponent(ctx.taskId) + "?detail=true",
    method: "GET",
    headers: { Accept: "application/json", Authorization: "Bearer " + ctx.apiKey },
  };
}

export function parseTaskResult(ctx, body) {
  const status = trimmed(objectValue(body).status).toLowerCase();
  if (!status) return { status: "UNKNOWN" };
  if (["queued", "waiting", "submitted", "running", "in_progress"].includes(status)) {
    return { status: status === "running" || status === "in_progress" ? "IN_PROGRESS" : "QUEUED" };
  }
  if (["completed", "succeeded"].includes(status)) {
    if (!imageEntries(body).length) return { status: "UNKNOWN", reason: "completed task must contain at least one image" };
    return { status: "SUCCESS", progress: "100%" };
  }
  if (["failed", "cancelled", "canceled"].includes(status)) {
    const message = trimmed(objectValue(body.error).message) || "image task failed";
    return { status: "FAILURE", progress: "100%", reason: message };
  }
  return { status: "UNKNOWN", reason: "unrecognized status: " + status };
}

function inlineImages(task) {
  const stored = objectValue(objectValue(task).data).images;
  return Array.isArray(stored) ? stored.filter(function (image) { return typeof image === "string" && image; }) : [];
}

export function listArtifacts(task) {
  if (task.status !== "SUCCESS") return [];
  if (objectValue(task.data).storedImage === true) return [{ key: "image", type: "image" }];
  const inline = inlineImages(task);
  if (inline.length) {
    return inline.map(function (_, index) {
      return { key: artifactKey(index), type: "image" };
    });
  }
  return imageEntries(task.data).map(function (_, index) {
    return { key: artifactKey(index), type: "image" };
  });
}

function inlineArtifactIndex(artifactKey) {
  if (artifactKey === "image") return 0;
  const match = /^image-([1-9]\d{0,2})$/.exec(artifactKey || "");
  return match ? Number(match[1]) - 1 : -1;
}

export function buildContentRequest(ctx) {
  const inline = inlineImages({ data: ctx.data });
  const index = inlineArtifactIndex(ctx.artifactKey);
  if (inline.length) {
    if (index < 0 || index >= inline.length) throw new Error("artifact_not_found");
    return { url: inline[index], method: "GET" };
  }
  if (index < 0) throw new Error("artifact_not_found");
  const entries = imageEntries(ctx.data);
  if (!entries[index]) throw new Error("artifact_not_found");
  return { url: trimmed(objectValue(entries[index]).download_url), method: ctx.clientRequest.method, credentialless: true };
}
