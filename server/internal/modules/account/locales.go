package account

import "embed"

// LocalesFS exposes the embedded zh-CN/en-US message catalogs for the account module.
//
//go:embed locales/*.toml
var LocalesFS embed.FS
