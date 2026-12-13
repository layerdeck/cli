package ams

import (
	"reflect"
	"strings"
	"testing"
)

var unknownSlot = map[string]any{"slot_index": 3, "status": "needs_confirmation", "candidates": []any{
	map[string]any{"spool_id": "sp-1", "short_code": "A1", "label": "Bambu PLA Basic Black", "current_weight_g": 812.5},
	map[string]any{"spool_id": "sp-2", "short_code": "B2", "label": "eSun PLA+ \x1b[31mRed", "current_weight_g": 640.0, "colour_distance": 3.14159},
}}

func TestAskAssignsThePickedSpoolAndSyncsAgain(t *testing.T) {
	w := newWorld(t)
	w.api.answerSlots(unknownSlot)
	w.tty, w.stdin = true, "2\n"
	code, out, errOut := w.run("", "--ask")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	want := "\nSlot 4 holds a spool Layerdeck does not know yet. Which is it?\n" +
		"  1. A1  Bambu PLA Basic Black  (812 g)\n" +
		"  2. B2  eSun PLA+ [31mRed  (640 g, colour distance 3.14)\n" +
		"  number, or Enter to skip: "
	if out != want {
		t.Errorf("stdout\n%q\nwant\n%q", out, want)
	}
	if got := w.api.assigned(); !reflect.DeepEqual(got, []string{"3 sp-2"}) {
		t.Errorf("assigned %q", got)
	}
	if n := len(w.api.sent()); n != 2 {
		t.Errorf("%d syncs, want 2", n)
	}
	if strings.Contains(errOut, "pick its spool on the printer page or run") {
		t.Errorf("with --ask the hint to run --ask is said: %q", errOut)
	}
}

// Spaces around the number count for nothing, as Python's strip().
func TestAskTakesANumberWithSpacesAroundIt(t *testing.T) {
	for _, answer := range []string{"2 \n", " 2\n", "\t2\r\n"} {
		w := newWorld(t)
		w.api.answerSlots(unknownSlot)
		w.tty, w.stdin = true, answer
		if code, _, errOut := w.run("", "--ask"); code != 0 {
			t.Fatalf("%q: exit %d: %s", answer, code, errOut)
		}
		if got := w.api.assigned(); !reflect.DeepEqual(got, []string{"3 sp-2"}) {
			t.Errorf("%q: assigned %q", answer, got)
		}
	}
}

// Anything but digits skips the slot, as Python's isdigit(): a sign, a
// fraction, a word.
func TestAskSkipsOnEnterOrANumberOutOfRange(t *testing.T) {
	for _, answer := range []string{"\n", "9\n", "0\n", "x\n", "", "+2\n", "-1\n", "2.0\n", "2 2\n"} {
		w := newWorld(t)
		w.api.answerSlots(unknownSlot)
		w.tty, w.stdin = true, answer
		if code, _, errOut := w.run("", "--ask"); code != 0 {
			t.Fatalf("%q: exit %d: %s", answer, code, errOut)
		}
		if len(w.api.assigned()) != 0 || len(w.api.sent()) != 1 {
			t.Errorf("%q: assigned %q, %d syncs", answer, w.api.assigned(), len(w.api.sent()))
		}
	}
}

// Without a terminal --ask is refused before anything is read or sent.
func TestAskNeedsATerminal(t *testing.T) {
	w := newWorld(t)
	code, _, errOut := w.run("", "--ask")
	if code != 2 || !strings.Contains(errOut, "--ask asks at a terminal, and this is not one") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if len(w.api.sent()) != 0 {
		t.Error("something was sent")
	}
	w.noRequest()
}
