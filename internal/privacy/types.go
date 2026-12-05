// Package privacy owns the private, revisioned privacy policy and the shared
// identifiers used by the masking data path. It deliberately does not import
// its pii or journal subpackages.
package privacy

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"
)

// Settings is the complete independent privacy policy. Its JSON names are the
// public v3 wire names. An empty ModelID represents omission in input only;
// published policy always has a selection.
type Settings struct {
	Enabled        bool              `json:"enabled"`
	Secrets        bool              `json:"secrets"`
	Personal       bool              `json:"personal"`
	Categories     map[string]bool   `json:"categories"`
	Words          []string          `json:"words"`
	WordsAnyCase   bool              `json:"words_any_case"`
	Rules          []Rule            `json:"rules"`
	Actions        map[string]string `json:"actions"`
	Allow          []string          `json:"allow"`
	PreserveFormat bool              `json:"preserve_format"`
	ModelEnabled   bool              `json:"model_enabled"`
	ModelID        string            `json:"model_id,omitempty"`
	// ModelEngine selects the local detector's execution engine. It is a
	// persisted preference: "ort" is the default and "go" the explicit choice.
	// A document that omits it reads as DefaultModelEngine. On a host where the
	// optional engine cannot run, the preference is retained but AstrLink Guard
	// runs Go.
	ModelEngine string `json:"model_engine,omitempty"`
	// ModelEngineThreads is the requested worker count for the optional engine.
	// Zero is the legacy/default spelling and reads as DefaultModelEngineThreads.
	// The detector clamps the effective value to its own safe core budget; this
	// setting only records the user's preference so switching engines back does
	// not lose it.
	ModelEngineThreads int `json:"model_engine_threads,omitempty"`
	// ModelCores selects which CPU cores AstrLink Guard may use. An empty value
	// is the default "all" and is never persisted; only "efficiency" is written,
	// so a user who never selects it keeps a document byte-identical to an
	// older build's document. The guard package applies it to later windows.
	ModelCores        string   `json:"model_cores,omitempty"`
	UnmaskedProviders []string `json:"unmasked_providers"`
	// AllowOpaqueMedia is the explicit trial permission for media and file
	// inputs whose bytes the privacy engine does not content-recognize. It is
	// not a substitute for Enabled and is never inferred from an exempt
	// provider or from omitted input.
	AllowOpaqueMedia bool `json:"allow_opaque_media"`

	// modelEngineOmitted and modelEngineThreadsOmitted record wire omission on
	// one decoded settings object. They are never serialized and published
	// snapshots clear them: a legacy write keeps the persisted preference,
	// while a programmatically constructed Settings is always explicit.
	modelEngineOmitted        bool
	modelEngineThreadsOmitted bool
	// modelCoresOmitted records that the wire object did not carry model_cores.
	// A legacy write inherits the persisted mode; an explicit "all" clears it.
	modelCoresOmitted bool
}

// Rule is a user-defined prefix or RE2 rule. Exactly one of Prefix and Regex is
// set. Kind is the safe placeholder/category name, not a value to detect.
type Rule struct {
	Kind   string `json:"kind"`
	Prefix string `json:"prefix,omitempty"`
	Regex  string `json:"regex,omitempty"`
}

// UpdateRequest is one complete compare-and-swap settings write.
type UpdateRequest struct {
	BaseRevision string   `json:"base_revision"`
	Settings     Settings `json:"settings"`
	RepairKey    bool     `json:"repair_key,omitempty"`
}

// WarningCleanupPending reports that the save reached its durable commit point
// but the transaction marker cleanup was not confirmed. It is a warning, not a
// save failure, and it never replaces ErrorCode.
const WarningCleanupPending = "privacy_cleanup_pending"

// Snapshot is the immutable view returned by Inspect and Update. Settings is a
// deep copy; ErrorCode is a fixed safe code when Available is false. WarningCode
// is always present on the wire and is either empty or a fixed safe warning.
type Snapshot struct {
	Revision    string   `json:"revision"`
	Available   bool     `json:"available"`
	Settings    Settings `json:"settings"`
	ErrorCode   string   `json:"error_code,omitempty"`
	WarningCode string   `json:"warning_code"`
}

// PrivacyVersion is the capability version of the privacy control document.
const PrivacyVersion = 2

const (
	ModelAstrLinkGuard = "astrlink-guard"
	ModelPrivacyFilter = "privacy-filter-q8"
)

// ModelEngineGo is the in-process engine every host can run. ModelEngineORT is
// only effective on a host whose platform capability allows it; elsewhere the
// detector runs Go, so a saved value never enables it by itself.
//
// DefaultModelEngine is the preference an omitted or empty value reads as.
const (
	ModelEngineGo      = "go"
	ModelEngineORT     = "ort"
	DefaultModelEngine = ModelEngineORT
)

// ModelCores selects AstrLink Guard's CPU budget. The empty persisted value and
// the wire spelling "all" mean every core the guard's own startup rule allows;
// "efficiency" runs only on the machine's efficiency cores where the host has
// them. The mode changes speed only: detection results, the detector epoch,
// caches and queued work are unaffected.
const (
	ModelCoresAll        = "all"
	ModelCoresEfficiency = "efficiency"
)

// DefaultModelEngineThreads is the requested worker count when the persisted
// setting is absent or zero. MaxModelEngineThreads bounds the accepted static
// value; the detector still clamps the effective count to its own core budget.
const (
	DefaultModelEngineThreads = 2
	MaxModelEngineThreads     = 4
)

func ValidModelID(id string) bool {
	return id == ModelAstrLinkGuard || id == ModelPrivacyFilter
}

func ValidModelEngine(engine string) bool {
	return engine == ModelEngineGo || engine == ModelEngineORT
}

// ValidModelCores accepts the two persisted wire spellings.
func ValidModelCores(mode string) bool {
	return mode == ModelCoresAll || mode == ModelCoresEfficiency
}

// PrivacyDocument is the flat control view of one instance's privacy state. It
// is a projection only: Settings, Categories and Model are copies, and the
// WarningCode field carries the Task 1 cleanup warning without turning it into
// an error or a save failure. It never contains paths, model bytes or secrets.
type PrivacyDocument struct {
	PrivacyVersion int                    `json:"privacy_version"`
	Revision       string                 `json:"revision"`
	Available      bool                   `json:"available"`
	ErrorCode      string                 `json:"error_code"`
	WarningCode    string                 `json:"warning_code"`
	Settings       Settings               `json:"settings"`
	Categories     []CategoryDescriptor   `json:"categories"`
	Model          ModelStatus            `json:"model"`
	Models         map[string]ModelStatus `json:"models"`
	// ModelEngineORTSupported is additive read-only Core metadata. It is only
	// emitted for the versioned privacy-wire opt-in and only when true, so an
	// older strict privacy v2 decoder keeps receiving the legacy document shape.
	// It reports the host plus verified-helper capability, not the saved
	// preference; a saved "ort" setting is not an enable signal where this is
	// false.
	ModelEngineORTSupported bool `json:"model_engine_ort_supported,omitempty"`
	// PrivacyWireVersion acknowledges the exact versioned wire opt-in. It is
	// present only in a response to that header and names the additive shape
	// (engine settings and actual model identity) this Core can produce. An
	// older Core ignores the unknown header and omits this field.
	PrivacyWireVersion int `json:"privacy_wire_version,omitempty"`
}

// PrivacyWireVersion is the current additive privacy wire shape acknowledged by
// privacy_wire_version.
const PrivacyWireVersion = 1

// ModelCommand identifies an operation target and optional revision precondition.
// Omission targets Q8 for compatibility with older control clients.
type ModelCommand struct {
	ModelID      string `json:"model_id,omitempty"`
	BaseRevision string `json:"base_revision,omitempty"`
}

// RequestMeta is the frozen request context the service needs to mask a body.
// Task 12 fills it from the already-frozen selection and PrepareRequest. Agent
// is fixed to "unknown" in this baseline; BaseURL is used only for the
// local-provider exception and is never stored.
//
// The full metadata is internal, not a wire payload: BaseURL may embed
// credentials, a path or a query, and the remaining fields identify one
// request. Formatting therefore prints only fixed, count-based facts, and JSON
// encoding is refused so an accidental persistence or log call cannot serialize
// it. A future journal copies the fields it is allowed to keep explicitly.
type RequestMeta struct {
	RequestID   string
	SessionHMAC string
	LinkID      string
	ProviderID  string
	PublicModel string
	BaseURL     string
	Agent       string
	StartedAt   time.Time
	// VibeAttribution records that the final request body carries the four
	// metadata values Sluice generated for a Mistral Vibe key. It is request
	// context, not a wire payload, and only those generated values may skip
	// ordinary scanning.
	VibeAttribution bool
}

func (m RequestMeta) String() string {
	return fmt.Sprintf("privacy.RequestMeta{request:%t session:%t link:%t provider:%t public_model:%t base_url:%t agent:%t started:%t}",
		m.RequestID != "", m.SessionHMAC != "", m.LinkID != "", m.ProviderID != "",
		m.PublicModel != "", m.BaseURL != "", m.Agent != "", !m.StartedAt.IsZero())
}

func (m RequestMeta) GoString() string { return m.String() }

// errRequestMetaNotSerializable rejects rather than redacts: a caller must
// copy an explicitly allowed field into its own type instead of persisting the
// whole internal request context.
var errRequestMetaNotSerializable = errors.New("privacy RequestMeta cannot be serialized")

// MarshalJSON refuses the value. It returns no partial document.
func (RequestMeta) MarshalJSON() ([]byte, error) { return nil, errRequestMetaNotSerializable }

// PreviewRequest is one draft preview. Settings is optional; when absent the
// currently published settings are previewed. BaseRevision must match the
// published revision so a stale draft is refused instead of misrepresented.
// Its JSON form is the intentional client payload.
type PreviewRequest struct {
	BaseRevision string    `json:"base_revision"`
	Text         string    `json:"text"`
	Settings     *Settings `json:"settings,omitempty"`
}

// String keeps the draft text and its settings out of logs and failure
// messages. The JSON wire form is unaffected.
func (r PreviewRequest) String() string {
	draft := "published"
	if r.Settings != nil {
		draft = r.Settings.String()
	}
	return fmt.Sprintf("privacy.PreviewRequest{base_revision:%t text_len:%d settings:%s}",
		r.BaseRevision != "", len(r.Text), draft)
}

func (r PreviewRequest) GoString() string { return r.String() }

// PreviewResult is a preview's masked text and safe hit summary. Simulation is
// true whenever the published policy is disabled, because then no real traffic
// is protected. Truncated reports that the text or the hit list was bounded.
type PreviewResult struct {
	Text       string `json:"text"`
	Hits       []Hit  `json:"hits"`
	Simulation bool   `json:"simulation"`
	Truncated  bool   `json:"truncated"`
}

// String keeps the previewed text out of logs and failure messages. Hit
// summaries are already placeholder-only, but they are reduced to counts here
// so no formatted value can grow an unbounded line. The JSON wire form is
// unaffected.
func (r PreviewResult) String() string {
	return fmt.Sprintf("privacy.PreviewResult{text_len:%d hits:%d simulation:%t truncated:%t}",
		len(r.Text), len(r.Hits), r.Simulation, r.Truncated)
}

func (r PreviewResult) GoString() string { return r.String() }

// ModelIdentity is the path-free, fixed detector identity a policy may bind.
// The zero value means no local model is selected. Engine is empty for the
// legacy in-process engine and "ort" for the optional out-of-process engine;
// the frozen policy identity stays engineless, while an actual result may carry
// the engine that produced it.
type ModelIdentity struct {
	ModelSHA256         string `json:"model_sha256"`
	HelperArchiveSHA256 string `json:"helper_archive_sha256"`
	Target              string `json:"target"`
	DetectorVersion     string `json:"detector_version"`
	Engine              string `json:"engine,omitempty"`
}

// DownloadReceipt is the safe, path-free result of creating or observing the
// single model installation operation. State is either "downloading" or
// "installed"; OperationID identifies that one operation so a repeated start
// can be matched without claiming a second download.
type DownloadReceipt struct {
	OperationID string `json:"operation_id"`
	State       string `json:"state"`
}

// Fixed values for ModelStatus.Device. The installer itself does not load a
// model, so it always reports DeviceUnknown; the inference backend replaces it
// with a detected device.
const (
	ModelDeviceUnknown = "unknown"
	ModelDeviceCPU     = "cpu"
	ModelDeviceMetal   = "metal"
	ModelDeviceVulkan  = "vulkan"
)

// ModelStatus is the complete, path-free model state shown by the control API.
// ErrorCode is either empty or one of the fixed privacy model error codes; it
// never contains an OS, URL, path or response detail. Done and Total are
// artifact bytes, while Size is the pinned model size. FailureCount is the
// number of consecutive detector failures and BackoffUntilMS is when the next
// attempt is allowed; both are additive opt-in details and are zero when the
// detector is not failing or not in backoff.
type ModelStatus struct {
	Supported   bool   `json:"supported"`
	Installed   bool   `json:"installed"`
	Downloading bool   `json:"downloading"`
	Loading     bool   `json:"loading"`
	Running     bool   `json:"running"`
	GPU         bool   `json:"gpu"`
	Done        int64  `json:"done"`
	Total       int64  `json:"total"`
	Size        int64  `json:"size"`
	Waiting     int    `json:"waiting"`
	LoadMS      int    `json:"load_ms"`
	OperationID string `json:"operation_id"`
	ModelID     string `json:"model_id"`
	Device      string `json:"device"`
	ErrorCode   string `json:"error_code"`
	// FailureCount and BackoffUntilMS are additive detail fields. They are only
	// emitted for a client that opted in with the fixed privacy-details header,
	// and are omitted while zero, so an older strict v2 decoder sees the exact
	// legacy status shape.
	FailureCount   int   `json:"failure_count,omitempty"`
	BackoffUntilMS int64 `json:"backoff_until_ms,omitempty"`
	// Cores and EfficiencyCores are additive, paired core facts. They are only
	// emitted for a client that opted in with the fixed privacy-cores header
	// and then always both appear, including 0/0 for Privacy Filter. A nil
	// pointer is the legacy shape; a non-nil pointer to zero still serializes.
	Cores           *int `json:"cores,omitempty"`
	EfficiencyCores *int `json:"efficiency_cores,omitempty"`
}

// WithCoreCounts returns the status with both negotiated core facts. The
// guard's shared CPU limit and the machine's efficiency-core count are
// reported only for AstrLink Guard; every other detector reports 0/0.
func (s ModelStatus) WithCoreCounts(cores, efficiencyCores int) ModelStatus {
	if s.ModelID != ModelAstrLinkGuard {
		cores, efficiencyCores = 0, 0
	}
	s.Cores = &cores
	s.EfficiencyCores = &efficiencyCores
	return s
}

// WithoutCoresDetails returns the status as a client that did not send the
// fixed privacy-cores opt-in must receive it.
func (s ModelStatus) WithoutCoresDetails() ModelStatus {
	s.Cores = nil
	s.EfficiencyCores = nil
	return s
}

// WithoutDetectorDetails returns the status as a client that did not send the
// fixed privacy-details opt-in must receive it. The detail fields are additive
// and zero values are omitted from JSON, so this projects the exact legacy v2
// status shape that an older strict decoder already accepts.
func (s ModelStatus) WithoutDetectorDetails() ModelStatus {
	s.FailureCount = 0
	s.BackoffUntilMS = 0
	return s
}

// WithoutDetectorDetails projects every model status of the document to the
// legacy v2 shape for a client that did not opt in to detector failure details.
// Engine settings and capability belong to the separate wire opt-in.
func (d PrivacyDocument) WithoutDetectorDetails() PrivacyDocument {
	d.Model = d.Model.WithoutDetectorDetails()
	if d.Models != nil {
		models := make(map[string]ModelStatus, len(d.Models))
		for id, status := range d.Models {
			models[id] = status.WithoutDetectorDetails()
		}
		d.Models = models
	}
	return d
}

// WithCoreCounts returns the document with the negotiated paired core facts on
// both the selected status and every nested entry. The guard's shared limit and
// the host's efficiency-core count are reported for AstrLink Guard; Privacy
// Filter reports 0/0. The same values are never a capability flag: the request
// header is the only opt-in, and this method only fills the response.
func (d PrivacyDocument) WithCoreCounts(cores, efficiencyCores int) PrivacyDocument {
	d.Model = d.Model.WithCoreCounts(cores, efficiencyCores)
	if d.Models != nil {
		models := make(map[string]ModelStatus, len(d.Models))
		for id, status := range d.Models {
			models[id] = status.WithCoreCounts(cores, efficiencyCores)
		}
		d.Models = models
	}
	return d
}

// WithoutCoresDetails strips the optional managed-core setting and every
// status's paired core facts for a client that did not send the fixed
// privacy-cores opt-in. The settings field is also never serialized for "all",
// so its absence is the legacy default.
func (d PrivacyDocument) WithoutCoresDetails() PrivacyDocument {
	d.Settings.ModelCores = ""
	d.Model = d.Model.WithoutCoresDetails()
	if d.Models != nil {
		models := make(map[string]ModelStatus, len(d.Models))
		for id, status := range d.Models {
			models[id] = status.WithoutCoresDetails()
		}
		d.Models = models
	}
	return d
}

// WithoutModelEngineDetails projects the document to the baseline privacy v2
// settings shape for a client that did not send the versioned wire opt-in. The
// omitted settings fields stay absent from JSON, so an older strict decoder
// never sees an unknown key.
func (d PrivacyDocument) WithoutModelEngineDetails() PrivacyDocument {
	d.Settings.ModelEngine = ""
	d.Settings.ModelEngineThreads = 0
	d.ModelEngineORTSupported = false
	d.PrivacyWireVersion = 0
	return d
}

// Policy is an immutable handle to one successfully published policy revision.
// Its settings and compiled expressions are private to this package so callers
// cannot mutate a policy already in use by requests.
type Policy struct {
	revision string
	data     *policyData
	model    ModelIdentity
	// detectorEpoch is the durable detector-selection epoch this handle froze
	// with its settings. It is bound atomically by Repository.Freeze so a
	// request cannot combine the old detector identity with a newer epoch (or
	// the reverse) when a publication lands concurrently.
	detectorEpoch uint64
}

type policyData struct {
	settings Settings
	rules    []compiledRule
}

type compiledRule struct {
	rule Rule
	re   *regexp.Regexp
}

// Revision returns the revision this handle froze.
func (p Policy) Revision() string { return p.revision }

// Available reports whether this handle was frozen from an open repository.
func (p Policy) Available() bool { return p.data != nil }

// MaskingEnabled reports the frozen policy's switch without exposing rules.
func (p Policy) MaskingEnabled() bool { return p.data != nil && p.data.settings.Enabled }

// ModelArtifact returns the fixed model identity bound to this policy. The
// repository always returns the zero value; the instance service binds it later.
func (p Policy) ModelArtifact() ModelIdentity { return p.model }

// DetectorEpoch returns the durable detector-selection epoch frozen with this
// policy. Zero means the handle did not come from a published repository
// snapshot (for example a preview's draft policy).
func (p Policy) DetectorEpoch() uint64 { return p.detectorEpoch }

// defaultSettings builds the approved first-run policy: disabled, secret rules
// armed, personal data and the local model off, and every collection empty.
func defaultSettings() Settings {
	return Settings{
		Enabled:            false,
		Secrets:            true,
		Personal:           false,
		Categories:         map[string]bool{},
		Words:              []string{},
		WordsAnyCase:       false,
		Rules:              []Rule{},
		Actions:            map[string]string{},
		Allow:              []string{},
		PreserveFormat:     false,
		ModelEnabled:       false,
		ModelID:            ModelAstrLinkGuard,
		ModelEngine:        DefaultModelEngine,
		ModelEngineThreads: DefaultModelEngineThreads,
		UnmaskedProviders:  []string{},
		AllowOpaqueMedia:   false,
	}
}

// EffectiveModelEngine returns the engine a detector may use, treating an empty
// value as DefaultModelEngine. It does not consult the host capability: a
// detector must also require that the optional engine is supported before using
// ORT.
func (s Settings) EffectiveModelEngine() string {
	if s.ModelEngine == "" {
		return DefaultModelEngine
	}
	return s.ModelEngine
}

// EffectiveModelEngineThreads returns the requested worker count with the
// legacy zero value mapped to the default. The detector still clamps it to its
// own core budget.
func (s Settings) EffectiveModelEngineThreads() int {
	if s.ModelEngineThreads == 0 {
		return DefaultModelEngineThreads
	}
	return s.ModelEngineThreads
}

// EffectiveModelCores returns the selected mode with the legacy/omitted value
// mapped to "all". The guard package applies it to windows started later.
func (s Settings) EffectiveModelCores() string {
	if s.ModelCores == "" {
		return ModelCoresAll
	}
	return s.ModelCores
}

// InheritModelEngine copies one persisted preference into fields the current
// wire payload omitted. A legacy Save or Preview therefore keeps the stored
// engine/threads instead of resetting them; fields that were present win even
// when they explicitly spell the default.
func (s Settings) InheritModelEngine(before Settings) Settings {
	if s.modelEngineOmitted {
		s.ModelEngine = before.EffectiveModelEngine()
	}
	if s.modelEngineThreadsOmitted {
		s.ModelEngineThreads = before.EffectiveModelEngineThreads()
	}
	s.modelEngineOmitted = false
	s.modelEngineThreadsOmitted = false
	return s
}

// InheritModelCores copies the persisted mode into a wire payload that omitted
// model_cores. An explicit value, including "all", always wins, so a current
// client can clear a saved "efficiency" without relying on an older writer.
func (s Settings) InheritModelCores(before Settings) Settings {
	if s.modelCoresOmitted {
		s.ModelCores = before.ModelCores
	}
	s.modelCoresOmitted = false
	return s
}

func cloneSettings(in Settings) Settings {
	out := in
	out.modelEngineOmitted = false
	out.modelEngineThreadsOmitted = false
	out.modelCoresOmitted = false
	out.Categories = make(map[string]bool, len(in.Categories))
	for k, v := range in.Categories {
		out.Categories[k] = v
	}
	out.Actions = make(map[string]string, len(in.Actions))
	for k, v := range in.Actions {
		out.Actions[k] = v
	}
	out.Words = append([]string{}, in.Words...)
	out.Allow = append([]string{}, in.Allow...)
	out.UnmaskedProviders = append([]string{}, in.UnmaskedProviders...)
	out.Rules = append([]Rule{}, in.Rules...)
	return out
}

func (s Settings) String() string {
	return fmt.Sprintf("privacy.Settings{enabled:%t secrets:%t personal:%t categories:%d words:%d rules:%d actions:%d allow:%d preserve_format:%t model_enabled:%t model_engine:%s model_engine_threads:%d model_cores:%s unmasked_providers:%d allow_opaque_media:%t}",
		s.Enabled, s.Secrets, s.Personal, len(s.Categories), len(s.Words), len(s.Rules),
		len(s.Actions), len(s.Allow), s.PreserveFormat, s.ModelEnabled,
		s.EffectiveModelEngine(), s.EffectiveModelEngineThreads(), s.EffectiveModelCores(),
		len(s.UnmaskedProviders), s.AllowOpaqueMedia)
}

func (s Settings) GoString() string { return s.String() }

func (r Rule) String() string {
	switch {
	case r.Prefix != "":
		return fmt.Sprintf("privacy.Rule{kind:%s set:prefix}", safeKindForDisplay(r.Kind))
	case r.Regex != "":
		return fmt.Sprintf("privacy.Rule{kind:%s set:regex}", safeKindForDisplay(r.Kind))
	default:
		return "privacy.Rule{unset}"
	}
}

func (r Rule) GoString() string { return r.String() }

func safeKindForDisplay(kind string) string {
	for _, r := range kind {
		if r < 'A' || r > 'Z' {
			if r < '0' || r > '9' {
				if r != '_' {
					return "invalid"
				}
			}
		}
	}
	if kind == "" {
		return "CUSTOM"
	}
	return kind
}

func (u UpdateRequest) String() string {
	return fmt.Sprintf("privacy.UpdateRequest{base_revision:redacted repair_key:%t settings:%s}",
		u.RepairKey, u.Settings.String())
}

func (u UpdateRequest) GoString() string { return u.String() }

func (s Snapshot) String() string {
	return fmt.Sprintf("privacy.Snapshot{revision:%q available:%t error_code:%q warning_code:%q settings:%s}",
		s.Revision, s.Available, s.ErrorCode, safeWarningForDisplay(s.WarningCode), s.Settings.String())
}

func safeWarningForDisplay(code string) string {
	switch code {
	case "":
		return ""
	case WarningCleanupPending:
		return code
	default:
		return "unknown"
	}
}

func (s Snapshot) GoString() string { return s.String() }

func (p Policy) String() string {
	if p.data == nil {
		return fmt.Sprintf("privacy.Policy{revision:%q unavailable}", p.revision)
	}
	return fmt.Sprintf("privacy.Policy{revision:%q model:%v settings:%s}",
		p.revision, p.model, p.data.settings.String())
}

func (p Policy) GoString() string { return p.String() }

// Priority separates interactive preview detection from a real request. A
// request must not be delayed behind preview work, and only a real request may
// publish known-value history.
type Priority int

const (
	RequestPriority Priority = iota
	PreviewPriority
)

func (p Priority) String() string {
	switch p {
	case RequestPriority:
		return "request"
	case PreviewPriority:
		return "preview"
	default:
		return "unknown"
	}
}

// Found is one model-detected byte range in a decoded text. Label is the safe
// category label supplied by the model; the engine maps it to a Candidate kind.
type Found struct {
	Start, End int
	Label      string
}

// FindResult is one model batch result. Matches is parallel to the texts passed
// to ModelFinder.Find. Wait is the measured queue wait, including a canceled
// queue item; loading and inference are not queue wait.
type FindResult struct {
	Matches       [][]Found
	ModelArtifact ModelIdentity
	// ActualModelArtifact is the engine that produced a cache or inference
	// result when it differs from the frozen policy identity. Zero means the
	// result is under ModelArtifact itself (the legacy in-process engine).
	ActualModelArtifact ModelIdentity
	Wait                time.Duration
	// Chunked is nil or parallel to Matches, marking texts read in overlapping pieces.
	Chunked []bool
}

// ModelFinder is the model detector boundary used by Engine. expected is the
// frozen policy identity; a finder must not substitute a newer artifact.
type ModelFinder interface {
	Find(ctx context.Context, texts []string, priority Priority, expected ModelIdentity) (FindResult, error)
}

// ModelManager is the complete local-detector surface the instance service
// coordinates: detection, the fixed artifact identity, safe status, explicit
// verification, the single download operation, artifact removal, the detection
// cache reset and shutdown. It embeds ModelFinder so a caller that only detects
// can depend on the narrower interface.
type ModelManager interface {
	ModelFinder

	// ArtifactIdentity is the fixed manifest projection of the selected model
	// and detector format. It performs no disk or key I/O.
	ArtifactIdentity() ModelIdentity
	// Status is the path-free artifact and detector state. It performs no disk
	// verification and needs no usable configuration key.
	Status() ModelStatus
	// Verify revalidates the private artifacts without starting a process.
	Verify(ctx context.Context) error
	// StartDownload creates or returns the single installation operation.
	StartDownload() (DownloadReceipt, error)
	// CancelDownload stops the current download and keeps a safe resume part.
	CancelDownload()
	// Remove deletes the private artifacts and the detection cache.
	Remove(ctx context.Context) error
	// ResetCache fences, then clears the detection cache. It needs no key.
	ResetCache(ctx context.Context) error
	// Close stops downloads, queued work and the helper, and joins them.
	Close(ctx context.Context) error
}

// Hit is a safe request-local summary. It never contains an original value.
// IDs are decimal local indexes and are stable for one Prepared request.
type Hit struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	By          string `json:"by"`
	Action      string `json:"action"`
	Placeholder string `json:"placeholder"`
	Length      int    `json:"length"`
	Count       int    `json:"count"`
}

// ProcessingStats is an immutable value copy. ModelArtifact is the frozen
// expected identity, including on model failure; it never claims a newer
// installed artifact. ReusedTexts counts the texts whose model detection came
// from ReusedModel's cache instead of the current detector; both stay zero when
// no other detector's result was reused.
type ProcessingStats struct {
	ModelArtifact ModelIdentity
	// ActualModelArtifact is the engine that produced the final attempt when it
	// differs from the frozen ModelArtifact. It stays zero on the unchanged Go
	// path and on failures that never produced an engine result.
	ActualModelArtifact ModelIdentity
	Masking             time.Duration
	ModelWait           time.Duration
	ReusedTexts         int
	ReusedModel         ModelIdentity
}

// TextMode selects whether restored text is plain response text or the string
// content of a tool-call arguments JSON document. JSONArguments escapes each
// original as inner-JSON string content; the caller still encodes the outer
// protocol event.
type TextMode int

const (
	// PlainText restores content and reasoning text.
	PlainText TextMode = iota
	// JSONArguments restores serialized arguments and keeps their previously
	// valid inner JSON valid.
	JSONArguments
)

// Channel fields used by the response adapter. Any other field is rejected;
// Choice and ToolIndex provide component isolation only, not a multi-choice
// protocol promise.
const (
	FieldContent   = "content"
	FieldReasoning = "reasoning"
	FieldArguments = "arguments"
)

// ChannelKey identifies one independent incremental restoration stream. The
// composite key prevents text from different choices, tools, or fields from
// being joined.
type ChannelKey struct {
	Choice    int
	ToolIndex int
	Field     string
}

// TextResult is the text produced by one ordinary or incremental restoration
// call. Restored counts the canonical replacement strings completed in this
// result only; it never contains an original and never claims downstream
// acknowledgment.
type TextResult struct {
	Text     string
	Restored map[string]uint64
}

// Restorer is an opaque request-local restoration handle. It owns this request's
// mapping lease plus bounded incremental channel state, never session history.
type Restorer struct {
	lease *MappingLease

	mu           sync.Mutex
	table        *restoreTable
	channels     map[ChannelKey]*restoreChannel
	pendingBytes int
	closed       bool
}

// CanRestore reports whether this request's lease holds any mapping that
// restoration could apply. A restorer that can never restore must not force a
// native relay to rebuild an unchanged payload. A nil restorer has nothing to
// restore; a closed or unavailable handle reports true so the strict path fails
// closed instead of silently skipping restoration.
func (r *Restorer) CanRestore() bool {
	if r == nil {
		return false
	}
	if r.lease == nil {
		return true
	}
	mappings := r.lease.snapshotMappings()
	return mappings == nil || len(mappings) != 0
}

func (r *Restorer) String() string {
	if r == nil || r.lease == nil {
		return "privacy.Restorer{uninitialized}"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return "privacy.Restorer{closed:true}"
	}
	return "privacy.Restorer{request_scoped:true}"
}

func (r *Restorer) GoString() string { return r.String() }
