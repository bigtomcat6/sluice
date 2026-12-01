package privacy

// The settings limits are part of the privacy wire contract. They are exported
// so the control API and GUI contract tests can use the same values without
// duplicating them.
const (
	MaxUpdateRequestBytes = 256 << 10

	// MaxDocumentResponseBytes is the successful privacy document response cap.
	// Raw request and on-disk settings stay at MaxUpdateRequestBytes; the extra
	// 2 KiB only covers the complete response projection.
	MaxDocumentResponseBytes = 264192

	MaxRules       = 32
	MaxKindBytes   = 24
	MinPrefixBytes = 3
	MaxPrefixBytes = 64
	MaxRegexBytes  = 300

	MaxWords            = 200
	MaxAllow            = 200
	MaxCustomValueBytes = 256

	privacyKeyBytes      = 32
	maxSettingsFileBytes = MaxUpdateRequestBytes + 4<<10
	maxKeyFileBytes      = privacyKeyBytes

	// Response restoration is request-local. The ordinary path is bounded to
	// the existing 32 MiB non-stream response budget. Incremental streams have
	// at most 128 logical channels, 256 KiB of retained candidate tail, and
	// bounded emitted chunks so a large original is never assembled whole.
	maxRestoreTextBytes    = 32 << 20
	maxRestoreChannels     = 128
	maxRestorePendingBytes = 256 << 10
	maxRestoreChunkBytes   = 512 << 10
	maxRestoreBraceTail    = 64
)
