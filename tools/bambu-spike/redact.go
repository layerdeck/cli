package main

import ldbambu "github.com/layerdeck/cli/internal/printer/bambu"

// A report is redacted as a capture is (ldbambu.Redaction, Python's
// redact()), and the Bambu cloud ids too: a model or design id names what
// the owner printed, and a report is meant to be published. "0" and ""
// (none) are kept. A capture keeps them, as Python's does, so it reads the
// same.
var cloudKeys = map[string]string{"model_id": "CLOUD", "design_id": "CLOUD", "project_id": "CLOUD"}

// cloudNote is the line a report adds to its "redacted" list.
const cloudNote = `the cloud ids in "model_id", "design_id" and "project_id" as "CLOUD-n" (a report only; "0" and empty are kept)`

// redactReport redacts a spike report, keeping the values under keep.
func redactReport(doc []byte, serial string, ips []string, accessCode string, keep ...string) ([]byte, error) {
	return ldbambu.Redaction{
		Serial: serial, IPs: ips, AccessCode: accessCode, Keep: keep, Extra: cloudKeys,
		Notes: append(append([]string{}, ldbambu.Redacted...), cloudNote),
	}.Apply(doc)
}

// redactDocument is a capture's redaction, for the tests.
func redactDocument(doc []byte, serial string, ips []string, accessCode string) ([]byte, error) {
	return ldbambu.Redaction{Serial: serial, IPs: ips, AccessCode: accessCode}.Apply(doc)
}
