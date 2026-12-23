// Package examples embeds the example scenarios so `chokepoint init` can write them out.
package examples

import _ "embed"

// Scenario is the starter scenario written by `chokepoint init`.
//
//go:embed scenario.yaml
var Scenario []byte
