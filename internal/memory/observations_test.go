package memory

import (
	"strings"
	"testing"

	"github.com/bdobrica/SecondContext/internal/config"
)

const validObservation = `{"summary":"Alex prefers small reviews.","type":"person_preference","quote":"Alex prefers small reviews.","evidence":"explicit_report","time_scope":"","expires_at":null,"people":["Alex"],"topics":[]}`

func TestObservationValidation(t *testing.T) {
	source := "Alex prefers small reviews. The deadline is Friday. My first car was an Opel Astra H from 2007."
	for _, tc := range []struct {
		name, raw string
		count     int
		valid     bool
	}{
		{"none", `{"observations":[]}`, 0, true},
		{"one", `{"observations":[` + validObservation + `]}`, 1, true},
		{"multiple", `{"observations":[` + validObservation + `,{"summary":"Deadline Friday.","type":"constraint","quote":"The deadline is Friday.","evidence":"explicit_report","time_scope":"Friday","expires_at":"2026-11-14T00:00:00Z","people":[],"topics":[]}]}`, 2, true},
		{"structured personal fact", `{"observations":[{"definition":"first_car","data":{"make":"Opel","model":"Astra H","year":2007},"summary":"The user's first car was a 2007 Opel Astra H.","type":"personal_fact","quote":"My first car was an Opel Astra H from 2007.","evidence":"explicit_report","time_scope":"past","expires_at":null,"people":[],"topics":["cars"]}]}`, 1, true},
		{"definition too long", `{"observations":[{"definition":"` + strings.Repeat("a", 121) + `","summary":"The user's first car was a 2007 Opel Astra H.","type":"personal_fact","quote":"My first car was an Opel Astra H from 2007.","evidence":"explicit_report","time_scope":"past","expires_at":null,"people":[],"topics":[]}]}`, 0, false},
		{"data too large", `{"observations":[{"definition":"first_car","data":{"blob":"` + strings.Repeat("x", 2001) + `"},"summary":"The user's first car was a 2007 Opel Astra H.","type":"personal_fact","quote":"My first car was an Opel Astra H from 2007.","evidence":"explicit_report","time_scope":"past","expires_at":null,"people":[],"topics":[]}]}`, 0, false},
		{"missing array", `{}`, 0, false},
		{"null array", `{"observations":null}`, 0, false},
		{"invented source", `{"observations":[` + strings.ReplaceAll(validObservation, "Alex prefers small reviews.", "Alex sent the review.") + `]}`, 0, false},
		{"inference", `{"observations":[` + strings.ReplaceAll(validObservation, "explicit_report", "inference") + `]}`, 0, false},
		{"invented person", `{"observations":[` + strings.ReplaceAll(validObservation, `["Alex"]`, `["Sam"]`) + `]}`, 0, false},
		{"missing scope", `{"observations":[` + strings.ReplaceAll(validObservation, `"time_scope":"",`, ``) + `]}`, 0, false},
		{"duplicate member", `{"observations":[],"observations":[]}`, 0, false},
		{"trailing JSON", `{"observations":[]} {}`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseObservations(tc.raw, source)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, err)
			}
			if tc.valid && len(got) != tc.count {
				t.Fatalf("got %#v", got)
			}
		})
	}
}

func TestBuildObservationPromptAndEmbeddingText(t *testing.T) {
	defaultPrompt := BuildObservationPrompt(nil)
	for _, want := range []string{"Lunes de Fiel", "April 6th", "Opel Astra H", "Bolt", "favourite_color"} {
		if !strings.Contains(defaultPrompt, want) {
			t.Fatalf("default prompt missing %q", want)
		}
	}

	customPrompt := BuildObservationPrompt([]config.LearningExample{{
		Input: "I live in Tallinn.",
		Observations: []config.LearningExampleObservation{{
			Definition: "city",
			Data:       map[string]any{"city": "Tallinn"},
			Summary:    "The user lives in Tallinn.",
			Type:       "personal_fact",
			Quote:      "I live in Tallinn.",
			Evidence:   "explicit_report",
			People:     []string{},
			Topics:     []string{"location"},
		}},
	}})
	if !strings.Contains(customPrompt, `"definition":"city"`) || strings.Contains(customPrompt, "Lunes de Fiel") {
		t.Fatalf("custom examples should override defaults cleanly")
	}

	plain := Observation{Summary: "Alex prefers small reviews."}
	if got := ObservationEmbeddingText(plain); got != plain.Summary {
		t.Fatalf("expected plain summary, got %q", got)
	}
	structured := Observation{
		Definition: "book_read",
		Data:       map[string]any{"author": "Pascal Bruckner", "title": "Lunes de Fiel"},
		Summary:    "The user read 'Lunes de Fiel' by Pascal Bruckner.",
	}
	got := ObservationEmbeddingText(structured)
	want := "The user read 'Lunes de Fiel' by Pascal Bruckner. | definition: book_read | data: author=Pascal Bruckner, title=Lunes de Fiel"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
