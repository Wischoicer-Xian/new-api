export const meta = {
  apiVersion: 1,
  key: "apinebula-connect",
  name: "ApiNebula",
  description: {
    en: "ApiNebula asynchronous image generation and editing",
    zh: "ApiNebula 异步图片生成与编辑",
  },
  version: "1.2.0",
  author: { name: "Wischoicer" },
  baseUrl: "https://img-api.apinebula.cc",
  models: ["apinebula-gpt-image-2", "apinebula-gpt-image-2.6"],
  fetchMode: "per_task",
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
  if (!["gpt-image-2", "gpt-image-2.6"].includes(resolvedModel)) throw new Error("unsupported upstream model");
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
    url: baseURL(ctx.baseUrl) + outbound.path,
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json", Authorization: "Bearer " + ctx.apiKey },
    body: outbound.body,
    action: outbound.operation,
  };
}

export function parseSubmitResponse(ctx, response) {
  const body = objectValue(response.body);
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
  const entries = imageEntries(task.data);
  if (!entries.length) return [];
  return entries.map(function (_, index) {
    return { key: artifactKey(index), type: "image" };
  });
}

export function buildContentRequest(ctx) {
  if (!/^image(?:-[1-9]\d{0,2})?$/.test(ctx.artifactKey || "")) throw new Error("artifact_not_found");
  const entries = imageEntries(ctx.data);
  const index = ctx.artifactKey === "image" ? 0 : Number(ctx.artifactKey.slice("image-".length)) - 1;
  if (!entries[index]) throw new Error("artifact_not_found");
  return { url: trimmed(objectValue(entries[index]).download_url), method: ctx.clientRequest.method, credentialless: true };
}
