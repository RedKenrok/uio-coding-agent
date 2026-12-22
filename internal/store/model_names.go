package store

import "strings"

// Runs store a provider and a model ID in separate columns, while the rest of uio names a model as provider/model, the form --model accepts. These SQL expressions compose that name for the run aliased r.
const (
	runModel = `r.provider||'/'||r.model`
	// runSubagentModel is empty when the run recorded no choice for new subagents.
	runSubagentModel = `CASE WHEN coalesce(r.subagent_model,'')='' THEN '' ELSE r.subagent_provider||'/'||r.subagent_model END`
)

// splitModel splits a provider/model name into the provider and the provider's model ID, which may itself contain slashes. An empty name gives two empty parts.
func splitModel(name string) (provider, model string) {
	provider, model, _ = strings.Cut(name, "/")
	return provider, model
}
