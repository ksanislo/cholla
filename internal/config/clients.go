package config

// ClientConfig is one user of Olla. Once any client is configured, every request needs
// a client's key.
type ClientConfig struct {
	// Keychain says which endpoints the client may use and what to present there, by
	// endpoint name. An endpoint that is not listed is never used for this client.
	Keychain map[string]KeychainEntry `yaml:"keychain"`
	// MaxRank caps the rank the client's requests may claim, 0 to 9. Nil means no cap.
	MaxRank *int   `yaml:"max_rank,omitempty"`
	Name    string `yaml:"name"`
	// Key is what the client sends to Olla. ${VAR} is expanded, as in endpoint auth.
	Key     string `yaml:"key,omitempty"`
	KeyFile string `yaml:"key_file,omitempty"`
	// RequestsPerMinute limits the client's inference requests. 0 means no limit.
	RequestsPerMinute int `yaml:"requests_per_minute,omitempty"`
}

// KeychainEntry is what a client's requests carry to one endpoint: a key of its own, or
// with Shared the endpoint's own auth.
type KeychainEntry struct {
	Key     string `yaml:"key,omitempty"`
	KeyFile string `yaml:"key_file,omitempty"`
	Shared  bool   `yaml:"shared,omitempty"`
}
