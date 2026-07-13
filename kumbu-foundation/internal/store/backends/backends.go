// Package backends is the blank-import aggregator: importing it registers all
// first-party backends with the store registry (STORAGE.md section 3). A lean
// build excludes drivers here with build tags once there is more than one
// external driver to exclude.
package backends

import (
	_ "github.com/js-holdings/kumbu/internal/store/clickhouse" // high volume
	_ "github.com/js-holdings/kumbu/internal/store/memory"     // dev/demo
	_ "github.com/js-holdings/kumbu/internal/store/postgres"   // bring-your-own
	_ "github.com/js-holdings/kumbu/internal/store/sqlite"     // default
)
