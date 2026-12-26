package models

import (
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// RuntimeSnapshot is the effective settings a message stores for its run, with the source of each value. It keeps the scalar settings and only the records of the run's model and the subagent model, with their providers: those are what the run used. Every other built-in or configured record is the same in every message, and keeping them made each snapshot about 100 KB, most of the database.
func (catalog Catalog) RuntimeSnapshot(model string) (map[string]any, map[string]core.SettingOrigin) {
	selected := map[string]config.Capability{}
	providers := map[string]bool{}
	keep := func(name string) {
		if name == "" {
			return
		}
		providers[providerOf(name)] = true
		if record, _, ok, err := catalog.record(name); err == nil && ok {
			selected[name] = record
		}
	}
	keep(model)
	keep(catalog.Subagents.Model)
	catalog.Models = selected
	effective, origins := catalog.Effective(catalog.EffectiveOrigin)
	for key := range effective {
		if name, ok := providerKey(key); ok && !providers[name] {
			delete(effective, key)
		}
	}
	for key := range origins {
		if name, ok := providerKey(key); ok && !providers[name] {
			delete(origins, key)
		}
	}
	return effective, origins
}

// providerOf returns the provider part of a provider/model name.
func providerOf(model string) string {
	provider, _, _ := strings.Cut(model, "/")
	return provider
}

// providerKey returns the provider that a providers.NAME.FIELD key belongs to, without the quotes a name with a dot needs.
func providerKey(key string) (string, bool) {
	parts, err := config.ParseKey(key)
	if err != nil || len(parts) < 2 || parts[0] != "providers" {
		return "", false
	}
	return parts[1], true
}

// EffectiveOrigin names the source of the effective value of the key parts. A model record field that no file, flag or run set comes from the catalog, so its source is the record's evidence: built in, downloaded from the provider, or the file that asserted the field.
func (catalog Catalog) EffectiveOrigin(parts []string) core.SettingOrigin {
	key := config.Key(parts)
	previous, exists := catalog.Origins[key]
	if exists && (previous.Kind == "user_config" || previous.Kind == "project_config" || previous.Kind == "flag" || previous.Kind == "conversation_start" || previous.Kind == "environment" || previous.Kind == "root_run") {
		return previous
	}
	if len(parts) != 3 || parts[0] != "models" {
		return catalog.Loaded.EffectiveOrigin(parts)
	}
	info := catalog.EvidenceFor(parts[1])
	kind := info.Source
	if kind != "provider" {
		kind = "builtin"
	}
	path := ""
	if kind == "provider" && catalog.generation != nil {
		path = catalog.generation.Path
	}
	detail := info.Digest
	if source, ok := info.Fields[parts[2]]; ok {
		if base, isExtends := strings.CutPrefix(source, "extends:"); isExtends {
			kind = "extends"
			detail = base
			path = ""
		} else {
			kind = source
		}
	}
	return core.SettingOrigin{Kind: kind, Path: path, Key: key, Detail: detail}
}
