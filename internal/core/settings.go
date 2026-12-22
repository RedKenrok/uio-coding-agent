package core

// Skill is one entry of a conversation's frozen skill catalog. Discovery produces it and every later message reuses the first message's catalog, so the store persists it as is.
type Skill struct {
	Scope                  string `json:"scope,omitempty"`
	Origin                 string `json:"resolved_path,omitempty"`
	Name                   string `json:"name"`
	Description            string `json:"description"`
	Path                   string `json:"path"`
	DisableModelInvocation bool   `json:"disable_model_invocation,omitempty"`
}

// SettingOrigin names the layer that supplied an effective setting, such as a config file, an environment variable or a flag. Messages keep it so settings inspection can explain a historical value after the files have changed.
type SettingOrigin struct {
	Kind   string `json:"kind"`
	Path   string `json:"path,omitempty"`
	Key    string `json:"key,omitempty"`
	Detail string `json:"detail,omitempty"`
}
