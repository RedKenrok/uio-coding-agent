// Package buildinfo keeps release metadata out of the frozen prompt and replay contract.
package buildinfo

// Version is the release version. Release builds replace it through linker flags, which adds no startup work.
var Version = "dev"

// Revision is the source revision the binary was built from. Release builds replace it through linker flags.
var Revision = "unknown"

// Schema is the version of the SQLite schema. internal/store upgrades an older database and decides from its min_reader whether a newer one opens.
const Schema = 33

// Renderer is the version of the code that turns stored history into provider requests. Changing it makes stored projections rebuild.
const Renderer = 2

// ToolSchema is the version of the tool definitions sent to providers. A conversation of another version cannot run tools, so it only moves when the meaning of a declared tool changes. An added tool keeps it.
const ToolSchema = 3
