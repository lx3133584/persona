package recordingview

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/recordingwire"
)

// SpaceRecordingName is the transcript's file name: the day it started in the owner's zone and its UUID, so the
// track's recordings/ sorts by day.
func SpaceRecordingName(id string, started time.Time, loc *time.Location) string {
	return started.In(loc).Format("2006-01-02") + "-" + id + ".md"
}

// RenderSpaceRecording is the transcript file of recording id saved into a track: a front matter with what the
// recording is and the categories it carries (the track's), its title, then one line per sentence with its time from
// the start. It is data the track's conversations read, not a prompt.
func RenderSpaceRecording(id string, u recordingwire.RecordingUpload, categories []string, loc *time.Location) string {
	var b strings.Builder
	quote := func(v string) string {
		out, _ := json.Marshal(v)
		return string(out)
	}
	cats := slices.Clone(categories)
	slices.Sort(cats)
	quoted := make([]string, len(cats))
	for i, c := range cats {
		quoted[i] = quote(c)
	}
	started := u.StartedAt.In(loc)
	b.WriteString("---\n")
	b.WriteString("recording: " + id + "\n")
	if u.Title != "" {
		b.WriteString("title: " + quote(u.Title) + "\n")
	}
	b.WriteString("kind: " + string(u.Kind) + "\n")
	b.WriteString("started_at: " + started.Format(time.RFC3339) + "\n")
	if u.EndedAt != nil {
		b.WriteString("ended_at: " + u.EndedAt.In(loc).Format(time.RFC3339) + "\n")
	}
	if u.Duration > 0 {
		fmt.Fprintf(&b, "duration_seconds: %d\n", int64(math.Round(u.Duration)))
	}
	if u.Language != "" {
		b.WriteString("language: " + quote(u.Language) + "\n")
	}
	b.WriteString("device: " + u.Device + "\n")
	fmt.Fprintf(&b, "complete: %t\n", u.Complete)
	fmt.Fprintf(&b, "revision: %d\n", u.Revision)
	b.WriteString("categories: [" + strings.Join(quoted, ", ") + "]\n")
	b.WriteString("---\n\n")
	title := u.Title
	if title == "" {
		title = started.Format("2006-01-02 15:04")
	}
	b.WriteString("# " + title + "\n\n")
	for _, sg := range u.Segments {
		b.WriteString("[" + spaceRecordingClock(sg.Start) + "] ")
		if sg.Echo {
			b.WriteString("(Persona) ")
		}
		b.WriteString(strings.Join(strings.Fields(sg.Text), " ") + "\n")
	}
	return b.String()
}

// spaceRecordingClock is seconds from the start as m:ss, or h:mm:ss from an hour on.
func spaceRecordingClock(sec float64) string {
	if sec < 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		sec = 0
	}
	t := int64(sec)
	h, m, ss := t/3600, (t%3600)/60, t%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, ss)
	}
	return fmt.Sprintf("%d:%02d", m, ss)
}
