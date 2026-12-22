package report

import (
	"os"

	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
)

// ProjectMatcher returns a cached predicate reporting whether a stored conversation directory belongs to project.
func ProjectMatcher(project string) func(string) bool {
	return projectFilter(project)
}

// projectFilter resolves a directory only once per listing or search, even if many conversations share it.
func projectFilter(project string) func(string) bool {
	matches := map[string]bool{"": false, project: true}
	return func(directory string) bool {
		if match, known := matches[directory]; known {
			return match
		}
		match := inside(directory, project)
		matches[directory] = match
		return match
	}
}

// inside keeps history for missing folders by stored path, but checks live paths for symlinks and nested worktrees.
func inside(directory, project string) bool {
	if directory == "" {
		return false
	}
	paths, err := discovery.Project(directory)
	if os.IsNotExist(err) {
		paths = discovery.Paths{Boundary: directory, Kind: "directory"}
	} else if err != nil {
		return false
	}
	return paths.InProject(project)
}
