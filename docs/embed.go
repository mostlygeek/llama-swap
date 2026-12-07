// Package docs embeds the documentation served by the Docs Agent.
package docs

import "embed"

//go:generate go run ./gen

// Files contains the knowledge base, configuration example, and introductory
// documentation. Large assets under docs/assets are deliberately excluded.
//
//go:embed kb config.example.yaml README.md
var Files embed.FS

// ConfigSchema is the configuration JSON schema. This file is canonical: it
// is edited here and published at
// https://raw.githubusercontent.com/mostlygeek/llama-swap/main/docs/config-schema.json
// for editors that validate config.yaml via a $schema URL.
//
//go:embed config-schema.json
var ConfigSchema []byte

// AgentPrompt is the Docs Agent system prompt, copied by `go generate ./docs`
// from ui/src/lib/prompts/docsAgent.ts, where it is edited.
//
//go:embed docs-agent-prompt.md
var AgentPrompt string
