package telemetry

import (
	"context"
	"encoding/json"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/logx"
)

// Fit is c cut to the contract's size: frames are dropped from the end
// until it is at most MaxCrashBytes.
func Fit(c Crash) Crash {
	if !ClientIDRE.MatchString(c.ClientID) {
		c.ClientID = ""
	}
	if len(c.Frames) > MaxFrames {
		c.Frames = c.Frames[:MaxFrames]
	}
	for len(c.Frames) > 0 {
		raw, err := json.Marshal(c)
		if err == nil && len(raw) <= MaxCrashBytes {
			break
		}
		c.Frames = c.Frames[:len(c.Frames)-1]
	}
	if c.Frames == nil {
		c.Frames = []Frame{}
	}
	return c
}

// SendCrashes sends q's waiting reports, oldest first, each with
// clientID, and takes each the server accepted, or refused for good (400,
// 413), out of q. It stops at the first that is not accepted, and returns
// that outcome; Accepted when every one went. Nothing waiting is Accepted
// too, with nothing sent.
func SendCrashes(ctx context.Context, client *api.Client, server, token, clientID string, q Queue) Outcome {
	pending := q.Pending()
	var done []Crash
	defer func() {
		if err := q.Drop(done); err != nil {
			logx.Warnf("the crash queue could not be updated (%v); a report may be sent twice", err)
		}
	}()
	for _, c := range pending {
		c.ClientID = clientID
		o := Post(ctx, client, server, CrashesPath, token, Fit(c))
		switch {
		case o.Kind == Accepted:
			done = append(done, c)
		case o.Kind == Refused && (o.Status == 400 || o.Status == 413):
			logx.Warnf("the server refused a crash report (HTTP %d); it is dropped", o.Status)
			done = append(done, c)
		default:
			return o
		}
	}
	return Outcome{Kind: Accepted}
}
