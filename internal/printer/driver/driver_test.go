package driver

import (
	"errors"
	"fmt"
	"testing"
)

func TestOnlySettingsErrorsNeedAPerson(t *testing.T) {
	for _, err := range []error{
		ErrNoAddress, ErrNoAccessCode, ErrAccessRefused,
		&TrustError{Err: ErrNotTrusted, Presented: "ab"},
		fmt.Errorf("connect: %w", &TrustError{Err: ErrCertificateChanged, Presented: "ab"}),
		fmt.Errorf("%w for printer SN: cannot read ca.pem", ErrCAFile),
		fmt.Errorf("%w: the certificate at 192.168.1.110 names \"X\", not serial SN", ErrWrongPrinter),
	} {
		if !NeedsPerson(err) {
			t.Errorf("NeedsPerson(%v) = false", err)
		}
	}
	for _, err := range []error{nil, ErrResnapshot, errors.New("connection refused")} {
		if NeedsPerson(err) {
			t.Errorf("NeedsPerson(%v) = true", err)
		}
	}
}

func TestATrustErrorNamesTheCertificate(t *testing.T) {
	err := error(&TrustError{Err: ErrCertificateChanged, Presented: "458cc0bc"})
	if !errors.Is(err, ErrCertificateChanged) || err.Error() != ErrCertificateChanged.Error()+" (sha256 458cc0bc)" {
		t.Fatalf("err = %v", err)
	}
}

func TestPhases(t *testing.T) {
	for p, want := range map[Phase][2]bool{
		PhasePreparing: {true, false}, PhaseRunning: {true, false}, PhasePaused: {true, false},
		PhaseFinished: {false, true}, PhaseFailed: {false, true}, PhaseIdle: {false, false}, PhaseUnknown: {false, false},
	} {
		if p.Active() != want[0] || p.Ended() != want[1] {
			t.Errorf("%q: active %v ended %v", p, p.Active(), p.Ended())
		}
	}
}
