package control

// UpdateStatus is the update part of Status: whether the daemon updates
// itself, on which channel, and what the last look at that channel found.
// Tested is the manifest's list of platforms tested on a real machine;
// Notice is the untested-platform sentence for this one, "" when it is
// tested or no manifest was read yet.
type UpdateStatus struct {
	AutoUpdate bool     `json:"auto_update"`
	Channel    string   `json:"channel"`
	CheckedAt  string   `json:"checked_at,omitempty"`
	Latest     string   `json:"latest,omitempty"`
	Tested     []string `json:"tested"`
	Notice     string   `json:"notice,omitempty"`
	Error      string   `json:"error,omitempty"`
}
