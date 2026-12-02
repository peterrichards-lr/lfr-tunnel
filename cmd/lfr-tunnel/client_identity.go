package main

import (
	"lfr-tunnel/pkg/client"
	"lfr-tunnel/pkg/config"
)

// applyClientIdentity records what this client was started as on the engine, for the Inspector
// to serve.
//
// IsCustomDomain was declared and served as access_control.is_custom_domain but never set, so it
// read false on every tunnel and the Inspector's "Vanity SNI Domain" pill never appeared (#2637).
// -domain only ever names a custom domain -- the gateway registers that exact host -- so the flag
// is the whole answer, and it is known before registration, like the subdomain beside it.
func applyClientIdentity(engine *client.InterceptorEngine, sub string, cfg *config.ClientConfig) {
	engine.ClientSubdomain = sub
	engine.IsCustomDomain = cfg.CustomDomain != ""
}
