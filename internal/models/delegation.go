package models

// SubagentChoice picks the model and effort new subagents start with. An unset model or effort inherits the primary choice, while an explicitly empty effort selects the provider default.
func (catalog Catalog) SubagentChoice(model, effort string) (string, string, error) {
	childModel, childEffort := catalog.Subagents.Model, catalog.Subagents.Effort
	if childModel == "" {
		childModel = model
	}
	if !catalog.Present("subagents.effort") {
		childEffort = effort
	}
	canonical, _, err := catalog.Resolve(childModel, childEffort)
	if err != nil {
		return "", "", err
	}
	return canonical, childEffort, nil
}
