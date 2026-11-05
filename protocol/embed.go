// Package protocol holds the contract shared with the hosted app.
package protocol

import _ "embed"

// ActionsJSON is the closed action list.
//
//go:embed actions.json
var ActionsJSON []byte
