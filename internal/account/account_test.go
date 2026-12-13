package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/netx"
)

const (
	sn1, sn2, sn3 = "01P00A000000001", "01P00A000000002", "01P00A000000003"
	id1, id2, id3 = "4f0c7a52-3b1e-4a63-9c43-000000000001", "4f0c7a52-3b1e-4a63-9c43-000000000002", "4f0c7a52-3b1e-4a63-9c43-000000000003"
)

// The cases of test_layerdeck_all.py's Account, and the rules of
// merge_account one at a time.
func TestMergeBringsTheConfigInLineWithTheAccount(t *testing.T) {
	cases := []struct {
		name    string
		have    []config.Printer
		remote  []Remote
		want    []config.Printer
		serials []string
		changed bool
	}{
		{
			// test_the_account_fills_in_ids_names_and_addresses
			name: "ids, names and addresses",
			have: []config.Printer{
				{Serial: sn1, IP: "192.168.1.10", AccessCode: "1"},
				{Serial: sn2, PrinterID: id2, IP: "192.168.1.20"},
			},
			remote: []Remote{
				{ID: id1, Name: "Bench", Serial: sn1, LocalIP: "192.168.1.11", Model: "P1S"},
				{ID: id2, Name: "No serial on the site", Serial: "", LocalIP: ""},
				{ID: id3, Name: "Unknown here, no serial", Serial: ""},
			},
			want: []config.Printer{
				{Serial: sn1, PrinterID: id1, Name: "Bench", IP: "192.168.1.11", AccessCode: "1"},
				{Serial: sn2, PrinterID: id2, Name: "No serial on the site", IP: "192.168.1.20"},
			},
			serials: []string{sn1, sn2},
			changed: true,
		},
		{
			name:    "a printer not in the config gets a new entry",
			have:    []config.Printer{{Serial: sn1, PrinterID: id1, Name: "Bench"}},
			remote:  []Remote{{ID: id1, Name: "Bench", Serial: sn1}, {ID: id2, Name: "Garage", Serial: sn2, LocalIP: "192.168.1.20"}},
			want:    []config.Printer{{Serial: sn1, PrinterID: id1, Name: "Bench"}, {Serial: sn2, PrinterID: id2, Name: "Garage", IP: "192.168.1.20"}},
			serials: []string{sn1, sn2},
			changed: true,
		},
		{
			name:    "nothing is removed from the config",
			have:    []config.Printer{{Serial: sn1, PrinterID: id1}, {Serial: sn2, PrinterID: id2}},
			remote:  []Remote{{ID: id1, Serial: sn1}},
			want:    []config.Printer{{Serial: sn1, PrinterID: id1}, {Serial: sn2, PrinterID: id2}},
			serials: []string{sn1},
			changed: false,
		},
		{
			name:    "the server's serial is trimmed",
			remote:  []Remote{{ID: id1, Serial: "  " + sn1 + "\t"}},
			want:    []config.Printer{{Serial: sn1, PrinterID: id1}},
			serials: []string{sn1},
			changed: true,
		},
		{
			name:    "a serial of the wrong shape is skipped",
			remote:  []Remote{{ID: id1, Serial: "01P-00A"}, {ID: id2, Serial: strings.Repeat("A", 41)}, {ID: id3, Serial: "../x"}},
			serials: []string{},
		},
		{
			name:    "the server's serial wins over the id's entry",
			have:    []config.Printer{{Serial: sn1, PrinterID: id1}},
			remote:  []Remote{{ID: id1, Serial: sn3}},
			want:    []config.Printer{{Serial: sn1, PrinterID: id1}, {Serial: sn3, PrinterID: id1}},
			serials: []string{sn3},
			changed: true,
		},
		{
			name:    "a name cleared on the website is cleared here",
			have:    []config.Printer{{Serial: sn1, PrinterID: id1, Name: "Bench"}},
			remote:  []Remote{{ID: id1, Serial: sn1}},
			want:    []config.Printer{{Serial: sn1, PrinterID: id1}},
			serials: []string{sn1},
			changed: true,
		},
		{
			name:    "the same as before changes nothing",
			have:    []config.Printer{{Serial: sn1, PrinterID: id1, Name: "Bench", IP: "192.168.1.11", AccessCode: "1"}},
			remote:  []Remote{{ID: id1, Name: "Bench", Serial: sn1, LocalIP: "192.168.1.11"}},
			want:    []config.Printer{{Serial: sn1, PrinterID: id1, Name: "Bench", IP: "192.168.1.11", AccessCode: "1"}},
			serials: []string{sn1},
		},
		{
			// The server lists every printer of the workspace, each with
			// its driver family; only Bambu printers are this client's.
			name: "only the Bambu printers of a mixed list",
			have: []config.Printer{{Serial: sn3, PrinterID: id3, Name: "Old name"}},
			remote: []Remote{
				{ID: id1, Name: "Bench", Serial: sn1, LocalIP: "192.168.1.11", Family: "bambu"},
				{ID: id2, Name: "Prusa", Serial: sn2, LocalIP: "192.168.1.12", Family: "prusa"},
				{ID: id3, Name: "Qidi", Serial: sn3, LocalIP: "192.168.1.13", Family: "qidi"},
			},
			want: []config.Printer{
				{Serial: sn3, PrinterID: id3, Name: "Old name"},
				{Serial: sn1, PrinterID: id1, Name: "Bench", IP: "192.168.1.11"},
			},
			serials: []string{sn1},
			changed: true,
		},
		{
			// An older server lists only Bambu printers and names no family.
			name:    "a list without a family is Bambu",
			remote:  []Remote{{ID: id1, Name: "Bench", Serial: sn1}, {ID: id2, Name: "Garage", Serial: sn2, Family: ""}},
			want:    []config.Printer{{Serial: sn1, PrinterID: id1, Name: "Bench"}, {Serial: sn2, PrinterID: id2, Name: "Garage"}},
			serials: []string{sn1, sn2},
			changed: true,
		},
		{
			name:    "an empty account changes nothing and follows nothing",
			have:    []config.Printer{{Serial: sn1, PrinterID: id1}},
			want:    []config.Printer{{Serial: sn1, PrinterID: id1}},
			serials: []string{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{Token: "t", Printers: tc.have}
			serials, changed := Merge(&cfg, tc.remote)
			if !reflect.DeepEqual(cfg.Printers, tc.want) {
				t.Errorf("printers\n got %+v\nwant %+v", cfg.Printers, tc.want)
			}
			want := map[string]bool{}
			for _, s := range tc.serials {
				want[s] = true
			}
			if !reflect.DeepEqual(serials, want) {
				t.Errorf("serials %v, want %v", serials, want)
			}
			if changed != tc.changed {
				t.Errorf("changed %v, want %v", changed, tc.changed)
			}
			if cfg.Token != "t" {
				t.Errorf("token %q", cfg.Token)
			}
		})
	}
}

// An entry the id matches is the last with that printer_id, as Python's
// dict comprehension keeps the last. The server gave printer id1 no
// serial, then sn2, then none again: the entry it follows is sn2's.
func TestMergeMatchesTheLastEntryWithTheID(t *testing.T) {
	cfg := config.Config{Printers: []config.Printer{{Serial: sn1, PrinterID: id1}}}
	for i, round := range []struct {
		serial string
		want   string
	}{{"", sn1}, {sn2, sn2}, {"", sn2}} {
		serials, _ := Merge(&cfg, []Remote{{ID: id1, Name: fmt.Sprint("round ", i), Serial: round.serial}})
		if !reflect.DeepEqual(serials, map[string]bool{round.want: true}) {
			t.Fatalf("round %d: serials %v, want %s", i, serials, round.want)
		}
	}
	want := []config.Printer{{Serial: sn1, PrinterID: id1, Name: "round 0"}, {Serial: sn2, PrinterID: id1, Name: "round 2"}}
	if !reflect.DeepEqual(cfg.Printers, want) {
		t.Errorf("printers\n got %+v\nwant %+v", cfg.Printers, want)
	}
}

// "printers": [] is no printers, as a config without the key: an account
// that adds none changes nothing.
func TestAnEmptyPrinterListIsNotAChange(t *testing.T) {
	var cfg config.Config
	if err := json.Unmarshal([]byte(`{"version":2,"printers":[]}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if _, changed := Merge(&cfg, nil); changed {
		t.Error("an empty account changed an empty list")
	}
	if _, changed := Merge(&cfg, []Remote{{ID: id1}}); changed {
		t.Error("a printer without a serial changed an empty list")
	}
}

// Merge never touches what the account does not give: the access code,
// the pins, the CA file, the AMS model and keys this binary does not know.
func TestMergeKeepsWhatOnlyThisComputerKnows(t *testing.T) {
	have := config.Printer{Serial: sn1, PrinterID: id1, AccessCode: "12345678", AccessCodeFile: "~/code",
		CertSHA256: "aa", FTPSCertSHA256: "bb", CAFile: "/ca.pem", AMSModel: "ams2"}
	cfg := config.Config{Printers: []config.Printer{have}}
	Merge(&cfg, []Remote{{ID: id1, Serial: sn1, Name: "Bench", LocalIP: "192.168.1.11"}})
	want := have
	want.Name, want.IP = "Bench", "192.168.1.11"
	if !reflect.DeepEqual(cfg.Printers[0], want) {
		t.Errorf("got %+v\nwant %+v", cfg.Printers[0], want)
	}
}

func serve(t *testing.T, status int, body string) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	var got []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

// test_fetch_reads_the_bridge_list_with_the_token
func TestFetchReadsTheBridgeListWithTheToken(t *testing.T) {
	srv, got := serve(t, http.StatusOK,
		`[{"id":"`+id1+`","name":"Bench","serial":"`+sn1+`","local_ip":"192.168.1.50","model":"P1S","family":"bambu","extra":1},`+
			`{"id":"`+id2+`","name":"MK4","serial":"`+sn2+`","model":"MK4S","family":"prusa"},"junk",{"name":"no id"},{"id":""},null]`)
	remote, err := Fetch(context.Background(), api.NewClient("layerdeck/test", netx.Dial()), srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	want := []Remote{
		{ID: id1, Name: "Bench", Serial: sn1, LocalIP: "192.168.1.50", Model: "P1S", Family: "bambu"},
		{ID: id2, Name: "MK4", Serial: sn2, Model: "MK4S", Family: "prusa"},
	}
	if !reflect.DeepEqual(remote, want) {
		t.Errorf("Fetch = %+v", remote)
	}
	if r := (*got)[0]; r.Method != http.MethodGet || r.URL.Path != "/v1/bridge/printers" || r.Header.Get("Authorization") != "Bearer tok" {
		t.Errorf("request %s %s %v", r.Method, r.URL.Path, r.Header)
	}
}

// A field of another type than the contract's reads as not given, and
// leaves the rest of the printer as it is.
func TestFetchReadsAWronglyTypedFieldAsNotGiven(t *testing.T) {
	srv, _ := serve(t, http.StatusOK, `[{"id":"`+id1+`","name":5,"serial":null,"local_ip":["x"],"family":3},{"id":7}]`)
	remote, err := Fetch(context.Background(), api.NewClient("t", netx.Dial()), srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	if want := []Remote{{ID: id1}}; !reflect.DeepEqual(remote, want) {
		t.Errorf("Fetch = %+v", remote)
	}
}

func TestFetchRefusesAnAnswerThatIsNotAList(t *testing.T) {
	for _, body := range []string{`{"printers":[]}`, `null`, `not json`, ``} {
		srv, _ := serve(t, http.StatusOK, body)
		_, err := Fetch(context.Background(), api.NewClient("t", netx.Dial()), srv.URL, "tok")
		if err == nil || !strings.Contains(err.Error(), "not a list") {
			t.Errorf("Fetch of %q = %v", body, err)
		}
	}
}

func TestFetchGivesAnErrorStatusAsAnHTTPError(t *testing.T) {
	srv, _ := serve(t, http.StatusUnauthorized, `{"error":{"code":"UNAUTHORIZED"}}`)
	_, err := Fetch(context.Background(), api.NewClient("t", netx.Dial()), srv.URL, "tok")
	var he *api.HTTPError
	if !errors.As(err, &he) || he.Status != 401 {
		t.Errorf("Fetch = %v", err)
	}
}

// test_fetch_needs_a_link: no token sends nothing.
func TestFetchNeedsALink(t *testing.T) {
	srv, got := serve(t, http.StatusOK, `[]`)
	_, err := Fetch(context.Background(), api.NewClient("t", netx.Dial()), srv.URL, "")
	if !errors.Is(err, ErrNotLinked) || !strings.Contains(err.Error(), "link") {
		t.Errorf("Fetch = %v", err)
	}
	if len(*got) != 0 {
		t.Errorf("%d requests sent without a token", len(*got))
	}
}

// Bambu says whether this client's driver follows the printer: a family of
// bambu, or none at all from a server older than the family.
func TestBambuIsTheBambuFamilyOrNone(t *testing.T) {
	for family, want := range map[string]bool{"": true, "bambu": true, "prusa": false, "qidi": false, "Bambu": false} {
		if got := (Remote{Family: family}).Bambu(); got != want {
			t.Errorf("Bambu() of family %q = %v, want %v", family, got, want)
		}
	}
}
