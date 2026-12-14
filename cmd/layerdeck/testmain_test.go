package main

import (
	"errors"
	"net/http"
	"testing"

	"github.com/layerdeck/cli/internal/testenv"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/version"
)

// noWebsite answers every request with an error: status, doctor and the
// screen look at the channels, and a test that does not serve releases
// itself (newReleases) must never reach the real website.
type noWebsite struct{}

func (noWebsite) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no website in this test")
}

func TestMain(m *testing.M) {
	updateSource = func(site string) *update.Source {
		return update.NewSource(site, "layerdeck/"+version.Version, nil).WithTransport(noWebsite{})
	}
	testenv.Main(m)
}
