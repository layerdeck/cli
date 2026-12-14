package control

// UpdateStatus is the update part of Status: whether the daemon updates
// itself, on which channel, and what the last look at that channel found.
// Tested is the manifest's list of platforms tested on a real machine;
// Notice is the untested-platform sentence for this one, "" when it is
// tested or no manifest was read yet. Site and Channels are what the
// website last said of every channel (update.Looks), for the Updates
// lines; Channels is empty before the first look.
type UpdateStatus struct {
	AutoUpdate bool             `json:"auto_update"`
	Channel    string           `json:"channel"`
	CheckedAt  string           `json:"checked_at,omitempty"`
	Latest     string           `json:"latest,omitempty"`
	Tested     []string         `json:"tested"`
	Notice     string           `json:"notice,omitempty"`
	Error      string           `json:"error,omitempty"`
	Site       string           `json:"site,omitempty"`
	Channels   []ChannelRelease `json:"channels,omitempty"`
	// Remote is the last update started from the website, nil for none.
	Remote *RemoteUpdate `json:"remote,omitempty"`
}

// RemoteUpdate is an update started from the website: when (RFC 3339),
// its state (checking, downloading, installing, restarting, done, failed,
// refused or up_to_date), the versions, and the error when it failed.
type RemoteUpdate struct {
	StartedAt string `json:"started_at"`
	State     string `json:"state"`
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ChannelRelease is what the website last said of one channel. Latest
// (or None, when the channel serves no release yet) is the last good
// answer, read at CheckedAt; TriedAt is the last try, and Error why it
// failed ("" when it did not). Unreachable says the website did not
// answer, as against an answer that was refused (a manifest that is not
// trusted). Times are RFC 3339.
type ChannelRelease struct {
	Channel     string `json:"channel"`
	Latest      string `json:"latest,omitempty"`
	None        bool   `json:"none,omitempty"`
	CheckedAt   string `json:"checked_at,omitempty"`
	TriedAt     string `json:"tried_at,omitempty"`
	Error       string `json:"error,omitempty"`
	Unreachable bool   `json:"unreachable,omitempty"`
}
