// The additive GET /api/v3/routing/extensions declaration. Decoding is
// deliberately lenient: an older Core returns 404 (all features off), and a
// newer Core may add keys this GUI does not know.
import { reactive } from "vue";
import { HttpError, type FetchSnapshotOptions } from "./api/client";
import { controlRequest } from "./config-client";
import type { AllocationMode } from "./allocation";

export interface RoutingExtensions {
  version: number;
  allocation_modes: AllocationMode[];
  first_token_timeout: boolean;
  patience: boolean;
  image_describer: boolean;
  whole_upstream: boolean;
  context_breakdown: boolean;
  cost: boolean;
  quota_expiring: boolean;
  session_titles: boolean;
  // Permission to read/write the additive instance-allocation-group variant.
  // It is distinct from the legacy allocation capability and never enables it.
  instance_allocation_groups: boolean;
}

export const NO_ROUTING_EXTENSIONS: RoutingExtensions = Object.freeze({
  version: 1, allocation_modes: [], first_token_timeout: false, patience: false, image_describer: false,
  whole_upstream: false, context_breakdown: false, cost: false, quota_expiring: false, session_titles: false,
  instance_allocation_groups: false,
});

// Shared by the settings dialog and every nested draft editor. App refreshes it
// on each connection identity; an old Core's 404 leaves every feature hidden.
export const routingExtensions = reactive<RoutingExtensions>({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] });
// A feature declaration is only trustworthy for the connected scope whose GET
// produced it. The config writer checks both the flag and this exact scope, so
// a previous Core's answer, a pending read or a late response cannot authorize
// a new document on a different connection.
export const routingExtensionVerification = reactive({ scope: "", verified: false });

export function setRoutingExtensions(value: RoutingExtensions, verifiedScope?: string): void {
  Object.assign(routingExtensions, value, { allocation_modes: [...value.allocation_modes] });
  routingExtensionVerification.scope = verifiedScope ?? "";
  routingExtensionVerification.verified = verifiedScope !== undefined;
}

export function clearRoutingExtensionVerification(): void {
  routingExtensionVerification.scope = "";
  routingExtensionVerification.verified = false;
}

const modes = new Set<AllocationMode>(["sequential", "balanced", "quota_first", "pace", "fastest", "weighted"]);
function knownMode(v: unknown): v is AllocationMode { return typeof v === "string" && modes.has(v as AllocationMode); }

export function decodeRoutingExtensions(raw: unknown): RoutingExtensions {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return { ...NO_ROUTING_EXTENSIONS, allocation_modes: [] };
  const r = raw as Record<string, unknown>;
  const flag = (key: keyof RoutingExtensions): boolean => r[key] === true;
  const allocation_modes = Array.isArray(r.allocation_modes) ? [...new Set(r.allocation_modes.filter(knownMode))] : [];
  return {
    version: typeof r.version === "number" && Number.isSafeInteger(r.version) ? r.version : 1,
    allocation_modes,
    first_token_timeout: flag("first_token_timeout"),
    patience: flag("patience"),
    image_describer: flag("image_describer"),
    whole_upstream: flag("whole_upstream"),
    context_breakdown: flag("context_breakdown"),
    cost: flag("cost"),
    quota_expiring: flag("quota_expiring"),
    session_titles: flag("session_titles"),
    instance_allocation_groups: flag("instance_allocation_groups"),
  };
}

export async function readRoutingExtensions(options: FetchSnapshotOptions): Promise<RoutingExtensions> {
  try {
    return decodeRoutingExtensions(await controlRequest(options, "GET", "routing/extensions"));
  } catch (error) {
    if (error instanceof HttpError && error.status === 404) return { ...NO_ROUTING_EXTENSIONS, allocation_modes: [] };
    throw error;
  }
}
