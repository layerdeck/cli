package status

import (
	"fmt"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/style"
)

// JobText is a printer's job in a few words: "printing benchy: 42 %,
// layer 12 of 80, 1h 34m left", with what the printer did not say left
// out; "" for no job.
func JobText(job *control.Job) string {
	if job == nil {
		return ""
	}
	verb := job.Phase
	if verb == "running" {
		verb = "printing"
	}
	name := job.Name
	if name == "" {
		name = "a job"
	}
	var parts []string
	if job.Percent != nil {
		parts = append(parts, fmt.Sprintf("%d %%", *job.Percent))
	}
	if job.Layer != nil {
		layer := fmt.Sprintf("layer %d", *job.Layer)
		if job.TotalLayers != nil && *job.TotalLayers > 0 {
			layer += fmt.Sprintf(" of %d", *job.TotalLayers)
		}
		parts = append(parts, layer)
	}
	if job.RemainingMin != nil {
		parts = append(parts, style.Duration(time.Duration(*job.RemainingMin)*time.Minute)+" left")
	}
	text := verb + " " + name
	if len(parts) > 0 {
		text += ": " + strings.Join(parts, ", ")
	}
	return text
}
