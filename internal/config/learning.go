package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

// LearningMode controls gateway-level automatic conversational learning behavior:
//   - opt_in (default): each authenticated subject enables/pauses learning individually.
//   - enabled: automatic learning is enabled by default for all subjects on this deployment;
//     subjects can still pause via PUT /memory/learning or temporary_chat.
//   - disabled: automatic conversational learning is disabled across the entire deployment.
type LearningMode string

const (
	LearningModeOptIn    LearningMode = "opt_in"
	LearningModeEnabled  LearningMode = "enabled"
	LearningModeDisabled LearningMode = "disabled"
)

const (
	maxLearningExamplesBytes = 64 * 1024
	maxLearningExamplesCount = 32
)

type LearningExampleObservation struct {
	Definition string         `json:"definition,omitempty"`
	Data       map[string]any `json:"data,omitempty"`
	Summary    string         `json:"summary"`
	Type       string         `json:"type"`
	Quote      string         `json:"quote"`
	Evidence   string         `json:"evidence,omitempty"`
	TimeScope  string         `json:"time_scope,omitempty"`
	People     []string       `json:"people,omitempty"`
	Topics     []string       `json:"topics,omitempty"`
}

type LearningExample struct {
	Input        string                       `json:"input"`
	Observations []LearningExampleObservation `json:"observations"`
}

// LearningConfig configures gateway-level automatic memory capture, the cheap
// extraction/analysis model, and optional few-shot extraction examples.
type LearningConfig struct {
	Mode           LearningMode
	BaseURL        string
	APIKey         string
	Model          string
	RequestTimeout time.Duration
	Examples       []LearningExample
}

func (c LearningConfig) EffectiveMode() LearningMode {
	if c.Mode == "" {
		return LearningModeOptIn
	}
	return c.Mode
}

func (c LearningConfig) EffectiveModel(fallback string) string {
	if strings.TrimSpace(c.Model) != "" {
		return strings.TrimSpace(c.Model)
	}
	return strings.TrimSpace(fallback)
}

func (c LearningConfig) UsesSeparateClient(openai OpenAIConfig) bool {
	base := strings.TrimSpace(c.BaseURL)
	if base != "" && strings.TrimRight(base, "/") != strings.TrimRight(strings.TrimSpace(openai.BaseURL), "/") {
		return true
	}
	key := strings.TrimSpace(c.APIKey)
	if key != "" && key != strings.TrimSpace(openai.APIKey) {
		return true
	}
	if c.RequestTimeout > 0 && c.RequestTimeout != openai.RequestTimeout {
		return true
	}
	return false
}

func (c LearningConfig) OpenAIConfig(fallback OpenAIConfig) OpenAIConfig {
	out := fallback
	if strings.TrimSpace(c.BaseURL) != "" {
		out.BaseURL = strings.TrimSpace(c.BaseURL)
	}
	if strings.TrimSpace(c.APIKey) != "" {
		out.APIKey = strings.TrimSpace(c.APIKey)
	}
	if strings.TrimSpace(c.Model) != "" {
		out.ChatModel = strings.TrimSpace(c.Model)
	}
	if c.RequestTimeout > 0 {
		out.RequestTimeout = c.RequestTimeout
	}
	return out
}

func loadLearningConfig(openai OpenAIConfig) (LearningConfig, error) {
	modeRaw := strings.ToLower(getEnv("LEARNING_MODE", string(LearningModeOptIn)))
	mode := LearningMode(modeRaw)
	switch mode {
	case LearningModeOptIn, LearningModeEnabled, LearningModeDisabled:
	default:
		return LearningConfig{}, fmt.Errorf("unsupported LEARNING_MODE %q: expected opt_in, enabled, or disabled", modeRaw)
	}

	baseURL := strings.TrimSpace(os.Getenv("LEARNING_BASE_URL"))
	if baseURL != "" {
		u, err := url.Parse(baseURL)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
			return LearningConfig{}, fmt.Errorf("invalid LEARNING_BASE_URL")
		}
	} else {
		baseURL = openai.BaseURL
	}

	apiKey := strings.TrimSpace(os.Getenv("LEARNING_API_KEY"))
	if apiKey == "" {
		apiKey = openai.APIKey
	}

	model := strings.TrimSpace(os.Getenv("LEARNING_MODEL"))
	if model == "" {
		model = openai.ChatModel
	}

	timeout := openai.RequestTimeout
	if rawTimeout := strings.TrimSpace(os.Getenv("LEARNING_REQUEST_TIMEOUT")); rawTimeout != "" {
		parsed, err := time.ParseDuration(rawTimeout)
		if err != nil || parsed <= 0 {
			return LearningConfig{}, fmt.Errorf("invalid LEARNING_REQUEST_TIMEOUT")
		}
		timeout = parsed
	}

	examples, err := loadLearningExamples()
	if err != nil {
		return LearningConfig{}, err
	}

	return LearningConfig{
		Mode:           mode,
		BaseURL:        baseURL,
		APIKey:         apiKey,
		Model:          model,
		RequestTimeout: timeout,
		Examples:       examples,
	}, nil
}

func loadLearningExamples() ([]LearningExample, error) {
	filePath := strings.TrimSpace(os.Getenv("LEARNING_EXAMPLES_FILE"))
	inline := strings.TrimSpace(os.Getenv("LEARNING_EXAMPLES_JSON"))
	if filePath != "" && inline != "" {
		return nil, fmt.Errorf("set either LEARNING_EXAMPLES_FILE or LEARNING_EXAMPLES_JSON, not both")
	}
	if filePath == "" && inline == "" {
		return nil, nil
	}
	var raw []byte
	if filePath != "" {
		info, err := os.Stat(filePath)
		if err != nil {
			return nil, fmt.Errorf("stat LEARNING_EXAMPLES_FILE: %w", err)
		}
		if info.Size() > maxLearningExamplesBytes {
			return nil, fmt.Errorf("LEARNING_EXAMPLES_FILE exceeds %d bytes", maxLearningExamplesBytes)
		}
		raw, err = os.ReadFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("read LEARNING_EXAMPLES_FILE: %w", err)
		}
	} else {
		if len(inline) > maxLearningExamplesBytes {
			return nil, fmt.Errorf("LEARNING_EXAMPLES_JSON exceeds %d bytes", maxLearningExamplesBytes)
		}
		raw = []byte(inline)
	}
	return ParseLearningExamples(raw)
}

func ParseLearningExamples(raw []byte) ([]LearningExample, error) {
	if len(raw) > maxLearningExamplesBytes {
		return nil, fmt.Errorf("learning examples exceed %d bytes", maxLearningExamplesBytes)
	}
	var examples []LearningExample
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&examples); err != nil {
		return nil, fmt.Errorf("parse learning examples: %w", err)
	}
	if len(examples) > maxLearningExamplesCount {
		return nil, fmt.Errorf("learning examples exceed maximum count of %d", maxLearningExamplesCount)
	}
	for i := range examples {
		ex := &examples[i]
		ex.Input = strings.TrimSpace(ex.Input)
		if ex.Input == "" || len(ex.Input) > 2000 {
			return nil, fmt.Errorf("learning example %d: input must be 1..2000 bytes", i+1)
		}
		if ex.Observations == nil {
			ex.Observations = []LearningExampleObservation{}
		}
		if len(ex.Observations) > 16 {
			return nil, fmt.Errorf("learning example %d: at most 16 observations allowed", i+1)
		}
		for j := range ex.Observations {
			obs := &ex.Observations[j]
			obs.Summary = strings.TrimSpace(obs.Summary)
			obs.Definition = strings.TrimSpace(obs.Definition)
			obs.Quote = strings.TrimSpace(obs.Quote)
			if obs.Summary == "" {
				return nil, fmt.Errorf("learning example %d observation %d: summary is required", i+1, j+1)
			}
			if obs.Type == "" {
				obs.Type = "personal_fact"
			}
			if obs.Quote == "" {
				obs.Quote = ex.Input
			}
			if obs.Evidence == "" {
				obs.Evidence = "explicit_report"
			}
			if obs.People == nil {
				obs.People = []string{}
			}
			if obs.Topics == nil {
				obs.Topics = []string{}
			}
		}
	}
	return examples, nil
}
