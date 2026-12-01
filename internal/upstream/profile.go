// Package upstream builds one configured request without dispatch or retries.
package upstream

const LocalReasoningField = "reasoning_content"

type ReasoningMapping struct {
	UpstreamField string
	LocalField    string
}
