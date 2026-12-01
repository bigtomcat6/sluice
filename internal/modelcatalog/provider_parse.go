package modelcatalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"sluice/internal/jsonstrict"
	"strings"
	"unicode/utf8"
)

func boundedJSON(r io.Reader, max int64, out any) error {
	raw, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil || int64(len(raw)) > max || !utf8.Valid(raw) || jsonstrict.CheckNoDuplicateKeys(raw) != nil {
		return ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(out) != nil {
		return ErrInvalid
	}
	return nil
}
func safeText(s string, max int) bool {
	if s == "" || len(s) > max || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 32 || r == 127 {
			return false
		}
	}
	return true
}
func importable(s string) bool {
	if !safeText(s, 256) {
		return false
	}
	for _, r := range s {
		if r < 32 || r > 126 {
			return false
		}
	}
	return true
}
func suggestedID(id string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(id) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-_")
	if s == "" {
		s = "model"
	}
	if s == id && len(s) <= 64 {
		return s
	}
	hash := sha256.Sum256([]byte(id))
	if len(s) > 53 {
		s = s[:53]
	}
	return s + "-" + hex.EncodeToString(hash[:5])
}
func baseItem(id string) CatalogItem {
	return CatalogItem{UpstreamID: id, SuggestedID: suggestedID(id), Importable: importable(id), Sources: map[string]FieldSource{"upstream_id": {Source: "provider"}}}
}
func ParseProvider(r io.Reader) ([]CatalogItem, error) {
	var v struct {
		Data []json.RawMessage `json:"data"`
	}
	if boundedJSON(r, ProviderMaxBytes, &v) != nil || v.Data == nil || len(v.Data) > ProviderMaxModels {
		return nil, ErrInvalid
	}
	items := make([]CatalogItem, 0, len(v.Data))
	seen := map[string]int{}
	for _, raw := range v.Data {
		var row providerRow
		if json.Unmarshal(raw, &row) != nil || !safeText(row.ID, 4096) {
			return nil, ErrInvalid
		}
		if i, ok := seen[row.ID]; ok {
			items[i].Conflict = true
			continue
		}
		item := baseItem(row.ID)
		if row.Name != nil && safeText(*row.Name, 256) {
			item.Name = row.Name
			item.Sources["name"] = FieldSource{Source: "provider"}
		}
		if details := parseProviderDetails(row); details != nil {
			item.Details = details
			item.Sources["details"] = FieldSource{Source: "provider"}
		}
		seen[row.ID] = len(items)
		items = append(items, item)
	}
	return items, nil
}
