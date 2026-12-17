export const meta = {
  apiVersion: 1,
  key: "apinebula-connect",
  name: "ApiNebula",
  description: {
    en: "ApiNebula image generation and editing",
    zh: "ApiNebula 图片生成与编辑",
  },
  version: "1.4.0",
  author: { name: "Wischoicer" },
  baseUrl: "https://img-api.apinebula.cc",
  // Chat image models live on a different host than the image-task API. The
  // channel binds one key for both, so both hosts are trusted recipients.
  allowedHosts: ["apinebula.cc"],
  // Chat image models answer a synchronous multimodal call on the chat host,
  // while task image models return a pollable task on the image-task host.
  models: [
    "apinebula-gpt-image-2", "apinebula-gpt-image-2.6",
    "gemini-nano-banana-3",
  ],
  fetchMode: "per_task",
  channelConfig: {
    type: "object",
    properties: {
      chat_image_models: {
        type: "string",
        title: { en: "Additional chat image models (CSV)", zh: "额外对话生图模型（逗号分隔）" },
      },
      chat_base_url: {
        type: "string",
        format: "url",
        title: { en: "Chat image base URL", zh: "对话生图接口地址" },
        default: "https://apinebula.cc",
      },
    },
  },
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

const CHAT_IMAGE_MODELS = ["gemini-nano-banana-3"];

// ApiNebula serves task image models from the image-task host and chat image
// models from the chat host. The channel binds one plugin and one key, so the
// protocol follows the mapped upstream model and the address follows the
// protocol. A channel may override the chat host without touching the plugin.
function isChatImageModel(ctx, model) {
  if (CHAT_IMAGE_MODELS.includes(model)) return true;
  if (!model || ["gpt-image-2", "gpt-image-2.6"].includes(model)) return false;
  return trimmed(objectValue(ctx.config).chat_image_models).split(",").map(trimmed).includes(model);
}

function chatBaseURL(ctx) {
  const config = objectValue(ctx.config);
  const configured = trimmed(config.chat_base_url) || "https://apinebula.cc";
  return baseURL(configured);
}

// Chat image responses embed the picture as a data URL inside the assistant
// message. Only real payloads count, so a text-only reply yields no image and
// fails the submission instead of settling an empty result.
function chatImages(body) {
  const images = [];
  for (const choice of Array.isArray(objectValue(body).choices) ? body.choices : []) {
    const content = objectValue(objectValue(choice).message).content;
    for (const part of Array.isArray(content) ? content : [content]) {
      const candidates = [];
      if (typeof part === "string") candidates.push(part);
      else {
        const value = objectValue(part);
        if (trimmed(value.image_url)) candidates.push(trimmed(value.image_url));
        else if (trimmed(value.url)) candidates.push(trimmed(value.url));
        else if (trimmed(value.text)) candidates.push(trimmed(value.text));
        else if (trimmed(value.b64_json)) candidates.push("data:image/png;base64," + trimmed(value.b64_json));
      }
      for (const candidate of candidates) {
        const matches = typeof candidate === "string" ? candidate.match(/data:image\/[a-z0-9.+-]+;base64,[a-z0-9+/=\s]+/gi) || [] : [];
        for (const match of matches) {
          if (images.length) throw new Error("expected exactly one image");
          const start = match.indexOf(",") + 1;
          images.push(match.slice(0, start).toLowerCase() + match.slice(start).replace(/\s/g, ""));
        }
      }
    }
  }
  return images;
}

function chatOutboundBody(ctx) {
  const body = objectValue(ctx.requestBody);
  const operation = body.operation;
  if (operation !== "generate" && operation !== "edit") throw new Error("operation must be generate or edit");
  const prompt = trimmed(body.prompt);
  if (!prompt) throw new Error("prompt is required");
  const images = operation === "edit" ? imageURLs(body.images) : [];
  if (operation === "edit" && !images.length) throw new Error("images are required for edit");
  if (operation === "generate" && body.images !== undefined) throw new Error("images are only supported for edit");
  if (body.n !== undefined) throw new Error("one submission generates one image; n is not supported");
  if (body.size !== undefined) throw new Error("size is not supported for this model");
  const content = [{ type: "text", text: prompt }];
  for (const url of images) content.push({ type: "image_url", image_url: { url: url } });
  return {
    body: {
      model: trimmed(ctx.upstreamModel).replace(/^apinebula-/, ""),
      modalities: ["image", "text"],
      messages: [{ role: "user", content: content }],
    },
    operation: operation,
  };
}

function imageEntries(task) {
  const data = objectValue(objectValue(task).detail).data;
  return Array.isArray(data) ? data.filter(function (entry) {
    return trimmed(objectValue(entry).download_url);
  }) : [];
}

// ApiNebula returns one entry per candidate image. A single submission has
// been observed to return three distinct candidates for one edit, so the
// count is a property of the response, never a fixed protocol constant.
function artifactKey(index) {
  return index === 0 ? "image" : "image-" + (index + 1);
}

function outboundBody(ctx) {
  const body = objectValue(ctx.requestBody);
  const operation = body.operation;
  if (operation !== "generate" && operation !== "edit") throw new Error("operation must be generate or edit");
  const prompt = trimmed(body.prompt);
  if (!prompt) throw new Error("prompt is required");
  const images = operation === "edit" ? imageURLs(body.images) : [];
  if (operation === "edit" && !images.length) throw new Error("images are required for edit");
  if (operation === "generate" && body.images !== undefined) throw new Error("images are only supported for edit");
  const quality = trimmed(body.quality);
  if (body.quality !== undefined && !["standard", "hd", "low", "medium", "high", "auto"].includes(quality)) throw new Error("unsupported quality");
  if (body.n !== undefined) throw new Error("one submission generates one image; n is not supported");
  if (body.size !== undefined) throw new Error("size is not supported for this model");
  if (!ctx || !trimmed(ctx.upstreamModel)) throw new Error("upstream model mapping is required");
  // The host leaves upstreamModel equal to the public model unless the channel
  // declares an explicit mapping. Accept that no-op alias, but never invent one.
  const upstreamModel = trimmed(ctx.upstreamModel) === trimmed(ctx.model) ? trimmed(ctx.model) : trimmed(ctx.upstreamModel);
  const resolvedModel = upstreamModel.replace(/^apinebula-/, "");
  if (!["gpt-image-2", "gpt-image-2.6"].includes(resolvedModel) && !isChatImageModel(ctx, resolvedModel)) {
    throw new Error("unsupported upstream model");
  }
  if (isChatImageModel(ctx, resolvedModel)) {
    const chat = chatOutboundBody(ctx);
    return {
      body: chat.body,
      operation: chat.operation,
      path: "/v1/chat/completions",
      chat: true,
      upstreamModel: resolvedModel,
    };
  }
  const upstream = { model: resolvedModel, prompt: prompt };
  if (quality) upstream.quality = quality;
  if (operation === "edit") upstream.images = images.map(function (url) { return { image_url: url }; });
  return { body: upstream, operation: operation, path: operation === "edit" ? "/v1/image-tasks/edits" : "/v1/image-tasks/generations" };
}

function imageURLs(value) {
  if (!Array.isArray(value)) throw new Error("images must be an array of {image_url}");
  if (value.length < 1 || value.length > 8) throw new Error("images must contain between 1 and 8 entries");
  return value.map(function (entry) {
    const item = objectValue(entry);
    const url = trimmed(item.image_url);
    if (!url) throw new Error("every images entry requires image_url");
    if (!/^https?:\/\/\S+$/i.test(url)) throw new Error("images entry image_url must be a valid http or https URL");
    return url;
  });
}

export function buildSubmitRequest(ctx) {
  const body = objectValue(ctx.requestBody);
  if (!ctx.model || body.model !== ctx.model) throw new Error("request model does not match the pinned model");
  const outbound = outboundBody(ctx);
  return {
    url: (outbound.chat ? chatBaseURL(ctx) : baseURL(ctx.baseUrl)) + outbound.path,
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json", Authorization: "Bearer " + ctx.apiKey },
    body: outbound.body,
    action: outbound.operation,
  };
}

export function parseSubmitResponse(ctx, response) {
  const body = objectValue(response.body);
  // A chat image model answers the submission with the finished picture, so
   // there is no vendor task to poll: the public ID already allocated by the
   // host becomes the task identity and the inline picture is the artifact.
  const model = trimmed(ctx.upstreamModel || ctx.model).replace(/^apinebula-/, "");
  if (isChatImageModel(ctx, model)) {
    const upstreamError = objectValue(body.error);
    if (upstreamError.message || body.code) {
      throw new Error("upstream rejected the submission: " + (trimmed(upstreamError.message) || trimmed(body.code)));
    }
    if (body.model && trimmed(body.model) !== model) throw new Error("unexpected upstream image model");
    const images = chatImages(body);
    if (!images.length) throw new Error("synchronous image response has no image");
    const taskId = trimmed(ctx.publicTaskId) || trimmed(body.id);
    if (!taskId) throw new Error("missing synchronous image response id");
    return {
      taskId: taskId,
      taskData: { storedImage: true, requestId: trimmed(body.id), model: model },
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
  return { taskId: taskID, taskData: body };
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
    const images = imageEntries(body);
    if (!images.length) return { status: "UNKNOWN", reason: "completed task must contain at least one image" };
    return { status: "SUCCESS", progress: "100%" };
  }
  if (["failed", "cancelled", "canceled"].includes(status)) {
    const message = trimmed(objectValue(body.error).message) || "image task failed";
    return { status: "FAILURE", progress: "100%", reason: message };
  }
  return { status: "UNKNOWN", reason: "unrecognized status: " + status };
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
  const entries = imageEntries(task.data);
  if (!entries.length) return [];
  return entries.map(function (_, index) {
    return { key: artifactKey(index), type: "image" };
  });
}

function inlineImages(task) {
  const stored = objectValue(objectValue(task).data).images;
  return Array.isArray(stored) ? stored.filter(function (image) { return typeof image === "string" && image; }) : [];
}

function inlineArtifactIndex(artifactKey) {
  if (artifactKey === "image") return 0;
  const match = /^image-([1-9]\d{0,2})$/.exec(artifactKey || "");
  return match ? Number(match[1]) - 1 : -1;
}

export function buildContentRequest(ctx) {
  const inline = inlineImages({ data: ctx.data });
  const inlineIndex = inlineArtifactIndex(ctx.artifactKey);
  if (inline.length) {
    if (inlineIndex < 0 || inlineIndex >= inline.length) throw new Error("artifact_not_found");
    return { url: inline[inlineIndex], method: "GET" };
  }
  if (inlineIndex < 0) throw new Error("artifact_not_found");
  const entries = imageEntries(ctx.data);
  const index = inlineIndex;
  if (!entries[index]) throw new Error("artifact_not_found");
  return { url: trimmed(objectValue(entries[index]).download_url), method: ctx.clientRequest.method, credentialless: true };
}
