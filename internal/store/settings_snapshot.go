package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// settingsPayload is the stored form of the configuration evidence of a first message. It is kept in its own table, keyed by its content hash, so identical settings are stored once.
type settingsPayload struct {
	ModelScope  string         `json:"model_scope,omitempty"`
	ProjectPath string         `json:"project_path"`
	Effective   map[string]any `json:"effective"`
	// OriginGroups holds the origins that carry the name of their own setting, which is nearly every one. Origins holds the others, and all of them in a snapshot of an older release.
	OriginGroups []originGroup                 `json:"origin_groups,omitempty"`
	Origins      map[string]core.SettingOrigin `json:"origins,omitempty"`
	Captured     json.RawMessage               `json:"captured,omitempty"`
}

// originGroup is one origin with every setting that came from it. A snapshot has far fewer origins than settings, so the paths of the settings files are not repeated for each setting.
type originGroup struct {
	Kind     string   `json:"kind"`
	Path     string   `json:"path,omitempty"`
	Detail   string   `json:"detail,omitempty"`
	Settings []string `json:"settings"`
}

// groupOrigins splits origins into groups and the ones that name another key than their setting. The order is fixed, because the digest of a snapshot covers its bytes.
func groupOrigins(origins map[string]core.SettingOrigin) ([]originGroup, map[string]core.SettingOrigin) {
	var groups []originGroup
	positions := map[core.SettingOrigin]int{}
	others := map[string]core.SettingOrigin{}
	for _, setting := range slices.Sorted(maps.Keys(origins)) {
		origin := origins[setting]
		if origin.Key != setting {
			others[setting] = origin
			continue
		}
		origin.Key = ""
		position, known := positions[origin]
		if !known {
			position = len(groups)
			positions[origin] = position
			groups = append(groups, originGroup{Kind: origin.Kind, Path: origin.Path, Detail: origin.Detail})
		}
		groups[position].Settings = append(groups[position].Settings, setting)
	}
	return groups, others
}

// expandOrigins is the reverse of groupOrigins.
func expandOrigins(groups []originGroup, others map[string]core.SettingOrigin) map[string]core.SettingOrigin {
	origins := map[string]core.SettingOrigin{}
	maps.Copy(origins, others)
	for _, group := range groups {
		for _, setting := range group.Settings {
			origins[setting] = core.SettingOrigin{Kind: group.Kind, Path: group.Path, Key: setting, Detail: group.Detail}
		}
	}
	return origins
}

// persistMessageSettings moves the configuration evidence of a message into the shared snapshot table and leaves only its digest on the message. Run identities remain on each message; only immutable configuration evidence is shared.
func persistMessageSettings(ctx context.Context, connection *sql.Conn, message Message) (Message, any, error) {
	if message.LocalSettings == nil {
		return message, nil, nil
	}
	local := *message.LocalSettings
	if local.SettingsDigest != "" {
		return message, nil, errors.New("settings reference must be hydrated before admission")
	}
	groups, others := groupOrigins(local.Origins)
	data := settingsPayload{ModelScope: local.ModelScope, ProjectPath: local.ProjectPath, Effective: local.Effective, OriginGroups: groups, Origins: others, Captured: local.Captured}
	raw, err := textutil.EncodeJSON(data)
	if err != nil {
		return message, nil, err
	}
	checksum := sha256.Sum256(raw)
	digest := hex.EncodeToString(checksum[:])
	if _, err = connection.ExecContext(ctx, `INSERT OR IGNORE INTO settings_snapshots(digest,payload_json) VALUES (?,?)`, digest, string(raw)); err != nil {
		return message, nil, err
	}
	local.SettingsDigest = digest
	local.ModelScope = ""
	local.ProjectPath = ""
	local.Effective = nil
	local.Origins = nil
	local.Captured = nil
	message.LocalSettings = &local
	return message, digest, nil
}

// hydrateMessage is the reverse of persistMessageSettings: it reads the snapshot behind the message's digest and verifies it against that digest. A positive byteLimit rejects a snapshot or a hydrated message larger than the limit, so bounded callers never load an oversized baseline.
func hydrateMessage(ctx context.Context, querier reader, message *Message, byteLimit int) error {
	local := message.LocalSettings
	if local == nil || local.SettingsDigest == "" {
		return nil
	}
	var raw sql.NullString
	query := `SELECT payload_json FROM settings_snapshots WHERE digest=?`
	arguments := []any{local.SettingsDigest}
	if byteLimit > 0 {
		query = `SELECT CASE WHEN length(CAST(payload_json AS BLOB))<=? THEN payload_json END FROM settings_snapshots WHERE digest=?`
		arguments = []any{byteLimit, local.SettingsDigest}
	}
	if err := querier.QueryRowContext(ctx, query, arguments...).Scan(&raw); err != nil {
		return err
	}
	if !raw.Valid {
		return errors.New("captured first-message baseline exceeds 1 MiB")
	}
	checksum := sha256.Sum256([]byte(raw.String))
	if hex.EncodeToString(checksum[:]) != local.SettingsDigest {
		return errors.New("settings snapshot digest mismatch")
	}
	var data settingsPayload
	if err := json.Unmarshal([]byte(raw.String), &data); err != nil {
		return err
	}
	local.ModelScope = data.ModelScope
	local.ProjectPath = data.ProjectPath
	local.Effective = data.Effective
	local.Origins = expandOrigins(data.OriginGroups, data.Origins)
	local.Captured = data.Captured
	local.SettingsDigest = ""
	if byteLimit > 0 {
		encoded, err := textutil.EncodeJSON(message)
		if err != nil {
			return err
		}
		if len(encoded) > byteLimit {
			return errors.New("captured first-message baseline exceeds 1 MiB")
		}
	}
	return nil
}
