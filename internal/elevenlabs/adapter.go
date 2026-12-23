package elevenlabs

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"net/url"

	"github.com/Microck/galleton/client"
)

// The Galleton release that the first command to need a login downloads. Keep it
// at the version of the client in go.mod.
//
//go:embed galleton.json
var pinned []byte

func Release() client.Release {
	var release client.Release
	if err := json.Unmarshal(pinned, &release); err != nil {
		panic(err) // The file is part of the build.
	}
	return release
}

// Provider describes the observed Firebase form exchange. The application key is
// public browser configuration; refresh tokens and user agents stay in the vault.
//
// The name is derived from the definition, because Galleton stops every session
// of a provider whose definition changes. This way a browser export with another
// application key, valid or not, cannot affect the logins of other profiles.
func Provider(apiKey string) client.ProviderConfig {
	definition := map[string]any{
		"kind":           "http",
		"origins":        []string{"https://securetoken.googleapis.com", APIBase},
		"refresh_url":    TokenURL + "?key=" + url.QueryEscape(apiKey),
		"refresh_method": "POST", "body_format": "form",
		"body":                     map[string]string{"grant_type": "refresh_token", "refresh_token": "${refresh_token}"},
		"refresh_headers":          map[string]string{"Origin": "https://elevenlabs.io", "Referer": "https://elevenlabs.io/", "User-Agent": "${secret.user_agent}"},
		"response":                 map[string]string{"access_token_pointer": "/access_token", "refresh_token_pointer": "/refresh_token", "expires_in_pointer": "/expires_in"},
		"refresh_interval_seconds": 3600, "refresh_before_seconds": 60, "timeout_seconds": 120,
	}
	raw, _ := json.Marshal(definition)
	sum := sha256.Sum256(raw)
	definition["name"] = "elevenlabs-" + hex.EncodeToString(sum[:8])
	raw, _ = json.Marshal(definition)
	return raw
}
