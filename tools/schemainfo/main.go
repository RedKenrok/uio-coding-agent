// Command schemainfo prints the database schema of this source and the oldest schema whose uio can still open a database it upgraded, separated by a space. tools/release-notes.sh reads it to tell users whether the previous release still opens their database.
package main

import (
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// main prints the two schema versions.
func main() {
	fmt.Println(buildinfo.Schema, store.MinimumReader())
}
