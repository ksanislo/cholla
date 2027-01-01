package config

import (
	"errors"
	"fmt"
	"strings"
)

// DefaultModelName is the name that means the default model. A task of this name in the ranking
// is that by itself, without default_model.
const DefaultModelName = "default"

// checkDefaultModel makes sure that only one place says what the default is. ranking may be nil.
func (c *Config) checkDefaultModel(ranking *ModelRanking) error {
	name := c.DefaultModel
	if name == "" {
		return nil
	}
	_, isClass := CutQualityClass(name)
	if strings.TrimSpace(name) != name || strings.Contains(name, "*") || isClass {
		return fmt.Errorf("default_model: %q must be the name of one task, alias or model", name)
	}
	isTask := ranking != nil && containsFold(ranking.TaskNames(), DefaultModelName)
	isAlias := false
	for alias := range c.ModelAliases {
		isAlias = isAlias || strings.EqualFold(alias, DefaultModelName)
	}
	same := strings.EqualFold(name, DefaultModelName)
	switch {
	case isTask && !same:
		return errors.New(`default_model is set, and the ranking has a task "default", which says the same thing; keep one of the two`)
	case isAlias && !same:
		return errors.New(`default_model is set, and model_aliases has a "default" that means something else; keep one of the two`)
	case same && !isTask && !isAlias:
		return errors.New(`default_model: nothing is called "default", so name a task, an alias or a model`)
	}
	return nil
}
