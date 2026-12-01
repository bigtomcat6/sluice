import { decodeCondition } from "../control/api/decode";
import type { Condition } from "../control/condition";
import { browserStorage, type StorageLike } from "./storage";

export const TEMPLATE_STORAGE_KEY = "model-router:target-group-templates:v1";
export const TEMPLATE_VERSION = 1;
export const MAX_TEMPLATES = 32;
export const MAX_TEMPLATE_NAME = 64;
export const MAX_TEMPLATE_BYTES = 128 * 1024;
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/;
const encoder = new TextEncoder();

export interface ConditionTemplate {
  name: string;
  when: Condition;
}

export type TemplateState =
  | { kind: "ready"; templates: ConditionTemplate[] }
  | { kind: "corrupt"; message: string }
  | { kind: "unavailable"; message: string };

export type TemplateWriteResult = { ok: true } | { ok: false; message: string };
export type TemplateNameResult = { ok: true; name: string } | { ok: false; message: string };

const UNAVAILABLE = "本机存储不可用，无法读取或保存条件模板；目标组保存不受影响。";
const CORRUPT = "本机条件模板数据损坏或版本无法识别；已保留原始数据，未覆盖。请先清除损坏的模板数据。";

function corrupt(): TemplateState { return { kind: "corrupt", message: CORRUPT }; }
function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

export function validTemplateName(raw: unknown): TemplateNameResult {
  if (typeof raw !== "string") return { ok: false, message: "模板名称无效。" };
  const name = raw.trim();
  if (!name) return { ok: false, message: "先填写模板名称。" };
  if (Array.from(name).length > MAX_TEMPLATE_NAME) return { ok: false, message: `模板名称最多 ${MAX_TEMPLATE_NAME} 个字符。` };
  if (CONTROL.test(name) || !name.isWellFormed()) return { ok: false, message: "模板名称包含无效字符。" };
  return { ok: true, name };
}

function readTemplates(raw: string): ConditionTemplate[] | null {
  let parsed: unknown;
  try { parsed = JSON.parse(raw); } catch { return null; }
  if (!isRecord(parsed) || Object.keys(parsed).some(key => key !== "version" && key !== "templates")) return null;
  if (parsed.version !== TEMPLATE_VERSION || !Array.isArray(parsed.templates) || parsed.templates.length > MAX_TEMPLATES) return null;
  const templates: ConditionTemplate[] = [], names = new Set<string>();
  try {
    for (const item of parsed.templates) {
      if (!isRecord(item) || Object.keys(item).some(key => key !== "name" && key !== "when")) return null;
      const name = validTemplateName(item.name);
      if (!name.ok || names.has(name.name)) return null;
      names.add(name.name);
      templates.push({ name: name.name, when: decodeCondition(item.when) });
    }
  } catch { return null; }
  return templates;
}

export function readTemplateState(storage: StorageLike | undefined = browserStorage()): TemplateState {
  if (!storage) return { kind: "unavailable", message: UNAVAILABLE };
  let raw: string | null;
  try { raw = storage.getItem(TEMPLATE_STORAGE_KEY); }
  catch { return { kind: "unavailable", message: UNAVAILABLE }; }
  if (raw === null) return { kind: "ready", templates: [] };
  if (typeof raw !== "string" || encoder.encode(raw).length > MAX_TEMPLATE_BYTES) return corrupt();
  const templates = readTemplates(raw);
  return templates === null ? corrupt() : { kind: "ready", templates };
}

export function writeTemplateState(storage: StorageLike | undefined, templates: ConditionTemplate[]): TemplateWriteResult {
  if (!storage) return { ok: false, message: UNAVAILABLE };
  if (templates.length > MAX_TEMPLATES) return { ok: false, message: `最多保存 ${MAX_TEMPLATES} 个本机模板。` };
  const json = JSON.stringify({ version: TEMPLATE_VERSION, templates });
  if (encoder.encode(json).length > MAX_TEMPLATE_BYTES) return { ok: false, message: "模板数据超过本机容量上限；模板未保存，请缩短条件后重试。" };
  try { storage.setItem(TEMPLATE_STORAGE_KEY, json); }
  catch { return { ok: false, message: "无法写入本机存储（可能已满或权限被拒绝）；模板未保存，输入已保留。" }; }
  return { ok: true };
}
