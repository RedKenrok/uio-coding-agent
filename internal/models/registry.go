package models

import (
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// Registry lists every setting leaf with its configured and effective values, like config.Registry, and adds what only the catalog knows: where model record fields came from, the efforts the selected models accept and the subagent choice the delegation policy derives.
func Registry(catalog Catalog) []config.Entry {
	entries := config.Registry(catalog.Loaded, catalog.EffectiveOrigin)
	for index := range entries {
		entries[index] = catalog.refine(entries[index])
	}
	return entries
}

// refine applies what a scalar row cannot state on its own: inherited subagent choices and effort levels of the selected model.
func (catalog Catalog) refine(entry config.Entry) config.Entry {
	switch entry.Key {
	case "effort":
		if _, capability, err := catalog.Resolve(catalog.Model, ""); err == nil {
			entry.Allowed = append([]string{""}, capability.Efforts...)
		}
	case "subagents.model", "subagents.effort":
		model := catalog.Model
		if childModel, childEffort, err := catalog.SubagentChoice(catalog.Model, catalog.Effort); err == nil {
			if !catalog.Present(entry.Key) {
				entry.Source = core.SettingOrigin{Kind: "derived", Key: entry.Key, Detail: "inherits effective primary choice"}
			}
			entry.Effective = childEffort
			if entry.Key == "subagents.model" {
				entry.Effective = childModel
			}
			model = childModel
		}
		if entry.Key == "subagents.model" {
			break
		}
		if _, capability, err := catalog.Resolve(model, ""); err == nil {
			entry.Allowed = append([]string{""}, capability.Efforts...)
		}
	}
	return entry
}
