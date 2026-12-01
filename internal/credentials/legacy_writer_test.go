package credentials

import (
	"context"
	"encoding/json"
)

type diskAccountWrite struct {
	ID                      string   `json:"id"`
	Provider                string   `json:"provider"`
	Type                    string   `json:"type"`
	Key                     *string  `json:"key,omitempty"`
	Ref                     *string  `json:"ref,omitempty"`
	Env                     *string  `json:"env,omitempty"`
	OpenRouterQuantizations []string `json:"openrouter_quantizations,omitempty"`
}
type diskAccountsWrite struct {
	Version  int                `json:"version"`
	Accounts []diskAccountWrite `json:"accounts"`
	Retired  []string           `json:"retired"`
}

func marshalAccounts(doc AccountFile) ([]byte, error) {
	if doc.Version == 0 {
		doc.Version = accountsVersion
	}
	if err := validateAccountDocument(doc); err != nil {
		return nil, err
	}
	out := diskAccountsWrite{Version: accountsVersion, Accounts: make([]diskAccountWrite, 0, len(doc.Accounts))}
	for _, acc := range doc.Accounts {
		entry := diskAccountWrite{ID: acc.ID, Provider: acc.Provider}
		switch acc.Auth.Type {
		case AuthTypeAPI:
			key := acc.Auth.Key
			entry.Type, entry.Key = AuthTypeAPI, &key
		case AuthTypeOpenCode:
			ref := acc.Auth.Ref
			entry.Type, entry.Ref = AuthTypeOpenCode, &ref
		case AuthTypeEnv:
			env := acc.Auth.Env
			entry.Type, entry.Env = AuthTypeEnv, &env
		}
		if acc.OpenRouterQuantizations != nil {
			norm, err := NormalizeQuantizations(acc.OpenRouterQuantizations)
			if err != nil {
				return nil, accountFieldError(0, "openrouter_quantizations", "must be a canonical non-empty array")
			}
			entry.OpenRouterQuantizations = norm
		}
		out.Accounts = append(out.Accounts, entry)
	}
	if doc.Retired == nil {
		out.Retired = []string{}
	} else {
		out.Retired = append([]string{}, doc.Retired...)
	}
	return json.Marshal(out)
}

// Only historical migration-input and shared atomic-writer tests can create an
// accounts document. Production exposes its migration reader, not a second store.
func WriteAccounts(path string, doc AccountFile) (AccountWriteResult, error) {
	return WriteAccountsContext(context.Background(), path, doc)
}
func WriteAccountsContext(ctx context.Context, path string, doc AccountFile) (AccountWriteResult, error) {
	if err := ctx.Err(); err != nil {
		return AccountWriteResult{}, err
	}
	raw, err := marshalAccounts(doc)
	if err != nil {
		return AccountWriteResult{}, err
	}
	if len(raw) > maxAccountsFileBytes {
		return AccountWriteResult{}, credErr(CodeFileInvalid, "accounts document exceeds %d bytes", maxAccountsFileBytes)
	}
	return writeAccountsAtomic(ctx, path, raw)
}
