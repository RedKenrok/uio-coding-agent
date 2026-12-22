// Package app composes configuration, shell routing and command handlers at the CLI boundary.
package app

// The shell completions and the generated reference sections come from the command table.
//go:generate go test -tags sqlite_omit_load_extension -run TestGeneratedFiles -update .
