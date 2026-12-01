package credentials

import (
	"fmt"

	"sluice/internal/protocol"
)

// ConvertRouterToV6 upgrades a parsed version 5 document by adding the explicit
// openai-chat protocol and version 6. A valid version 6 document is returned
// unchanged. It never mutates its input and performs no disk I/O.
func ConvertRouterToV6(doc RouterDocument) (RouterDocument, error) {
	if doc.Version != 5 && doc.Version != RouterVersionCurrent {
		return RouterDocument{}, routerError("version", "requires version 5")
	}
	converted := doc
	converted.Providers = make([]RouterProvider, len(doc.Providers))
	copy(converted.Providers, doc.Providers)
	if doc.Version == 5 {
		converted.Version = RouterVersionCurrent
		for i := range converted.Providers {
			if converted.Providers[i].Protocol != "" && converted.Providers[i].Protocol != protocol.OpenAIChat {
				return RouterDocument{}, routerError(fmt.Sprintf("providers[%d].protocol", i), "not allowed in version 5")
			}
			converted.Providers[i].Protocol = protocol.OpenAIChat
		}
		return converted, nil
	}
	for i := range converted.Providers {
		if converted.Providers[i].Protocol == "" {
			return RouterDocument{}, routerError(fmt.Sprintf("providers[%d].protocol", i), "required field")
		}
		if _, err := protocol.Parse(string(converted.Providers[i].Protocol)); err != nil {
			return RouterDocument{}, routerError(fmt.Sprintf("providers[%d].protocol", i), "unsupported protocol")
		}
	}
	return converted, nil
}
