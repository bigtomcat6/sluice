// Exact capability sets from the approved contract, written independently of
// the production decoder so drift is detected rather than mirrored.
export const v1Capabilities = {
  version: 1 as const,
  max_attempts: 2 as const,
  retryable_statuses: [429, 502, 503, 504] as const,
};

// The failure-policy v2 status set is also the exact v3/v4 capability set.
export const v2Statuses = [
  400, 401, 402, 403, 404, 408, 422, 429,
  500, 501, 502, 503, 504, 505, 506, 507, 508, 509, 510, 511, 512, 513, 514, 515, 516, 517, 518, 519, 520,
  521, 522, 523, 524, 525, 526, 527, 528, 529, 530, 531, 532, 533, 534, 535, 536, 537, 538, 539, 540,
  541, 542, 543, 544, 545, 546, 547, 548, 549, 550, 551, 552, 553, 554, 555, 556, 557, 558, 559, 560,
  561, 562, 563, 564, 565, 566, 567, 568, 569, 570, 571, 572, 573, 574, 575, 576, 577, 578, 579, 580,
  581, 582, 583, 584, 585, 586, 587, 588, 589, 590, 591, 592, 593, 594, 595, 596, 597, 598, 599,
] as const;

export const v2Capabilities = {
  version: 2 as const,
  max_attempts: 2 as const,
  retryable_statuses: v2Statuses,
};

// The feature-v3 four-field bytes are provenance only
// (5d068a24a21a573ad27c53fb714c9dc533079660:internal/control/failover.go);
// current consumers accept exactly feature 4 and 5, never a fabricated v3 mode.
export const v3Capabilities = {
  version: 3 as const,
  max_attempts: 4 as const,
  default_attempts: 2 as const,
  retryable_statuses: v2Statuses,
};

// v4 keeps every v3 field and adds the exact provider/model capacity bounds.
// This remains the current feature-4 fixture: no allocation member.
export const v4Capabilities = {
  version: 4 as const,
  max_attempts: 4 as const,
  default_attempts: 2 as const,
  retryable_statuses: v2Statuses,
  limits: {
    units: ["requests", "tokens"] as const,
    windows: ["second", "minute"] as const,
    max_rates: 4 as const,
    max_concurrency: 1024 as const,
    max_global_concurrency: 128 as const,
  },
};

// v5 is the same exact v4 response plus the required closed allocation
// declaration. The historical v3 fixture above is provenance only; it is never
// a runtime capability variant.
export const v5Capabilities = {
  ...v4Capabilities,
  version: 5 as const,
  allocation: {
    modes: ["sequential", "balanced"] as const,
    scope: "actual_path" as const,
    retry_429: "shared_attempts" as const,
  },
};

// v6 keeps v5 unchanged and requires the explicit unlimited policy value. The
// numeric max stays 4; -1 is the only unlimited spelling a current Core offers.
export const v6Capabilities = {
  ...v5Capabilities,
  version: 6 as const,
  unlimited_attempts: -1 as const,
};
