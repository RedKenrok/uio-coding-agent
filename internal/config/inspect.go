package config

import toml "github.com/pelletier/go-toml/v2"

// EditValidator checks an edited settings file before Edit replaces it. The user file must be valid on its own, because every project inherits it, and the combination with the other layer must be valid too. The other layer is reread during the locked edit rather than taken from loaded, so inherited values are never written into the edited file. checkModels checks what the settings ask of the model catalog, such as the model and effort choices; the models package provides it, because settings cannot resolve models.
func (loaded Loaded) EditValidator(path, project string, checkModels func(Loaded) error) func([]byte) error {
	return func(content []byte) error {
		var edited map[string]any
		if err := toml.Unmarshal(content, &edited); err != nil {
			return err
		}
		// The edited file may still hold a key this version does not know; it is ignored when loaded, so it must not stop an edit of another key.
		if _, err := upgradeLayer(path, edited); err != nil {
			return err
		}
		other := loaded.Path
		if path == loaded.Path {
			other = project
		}
		layer, _, err := ReadLayer(other, other != "" && other == project)
		if err != nil {
			return err
		}
		if path == loaded.Path {
			if err = checkLayers(checkModels, layerFile{"user_config", path, edited}); err != nil {
				return err
			}
			return checkLayers(checkModels, layerFile{"user_config", path, edited}, layerFile{"project_config", project, layer})
		}
		return checkLayers(checkModels, layerFile{"user_config", other, layer}, layerFile{"project_config", path, edited})
	}
}

// checkLayers validates files merged over the defaults, and then what checkModels checks.
func checkLayers(checkModels func(Loaded) error, files ...layerFile) error {
	loaded, err := layered(files...)
	if err == nil {
		err = validateSettings(loaded.Settings)
	}
	if err == nil {
		err = checkModels(loaded)
	}
	return err
}
