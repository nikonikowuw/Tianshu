package navigation

import "embed"

// LocalesFS embeds menu labels and navigation-specific validation messages.
//
//go:embed locales/*.toml
var LocalesFS embed.FS
