package config

import (
	"fmt"
	"regexp"
	"strings"
)

// Voice model kinds. They match the coordinator media rate card kinds.
const (
	AudioKindSpeech        = "speech"
	AudioKindTranscription = "transcription"
	AudioKindRealtime      = "realtime"
)

// RouterBackendAudioUpstreamConfig is one place a voice model can be served.
type RouterBackendAudioUpstreamConfig struct {
	BaseURL string `yaml:"base_url" json:"base_url"`
	APIKey  string `yaml:"api_key" json:"-"`
	// UpstreamID is the model name sent upstream.
	UpstreamID string `yaml:"upstream_id" json:"upstream_id"`
	// Path is appended to base_url (default /v1/audio/speech,
	// /v1/audio/transcriptions or /v1/realtime by kind).
	Path string `yaml:"path,omitempty" json:"path,omitempty"`
}

// RouterBackendAudioModelConfig is one routed voice model (SPEC-006-R041):
// speech on POST /v1/audio/speech, transcription on
// POST /v1/audio/transcriptions, realtime on GET /v1/realtime. The price is
// the credits_per_unit row of the same id and kind in the coordinator's
// billing.media_rate_card.
type RouterBackendAudioModelConfig struct {
	ID      string   `yaml:"id" json:"id"`
	Kind    string   `yaml:"kind" json:"kind"`
	Aliases []string `yaml:"aliases,omitempty" json:"aliases,omitempty"`
	OwnedBy string   `yaml:"owned_by,omitempty" json:"owned_by,omitempty"`
	// Upstreams are tried in order. The next one is used only while nothing
	// has been delivered: a refused connection, a 429 or a 5xx.
	Upstreams []RouterBackendAudioUpstreamConfig `yaml:"upstreams" json:"upstreams"`
	// TimeoutSeconds bounds one speech or transcription job (default 120,
	// max 600).
	TimeoutSeconds  int      `yaml:"timeout_s,omitempty" json:"timeout_s,omitempty"`
	AllowedAccounts []string `yaml:"allowed_accounts,omitempty" json:"allowed_accounts,omitempty"`

	// Voices lists the accepted voices (speech and realtime); the first is
	// the speech default. Required for speech.
	Voices []string `yaml:"voices,omitempty" json:"voices,omitempty"`
	// Formats lists the accepted speech response formats, first is default.
	Formats []string `yaml:"formats,omitempty" json:"formats,omitempty"`
	// MaxCharacters caps the input of one speech request (default 4096).
	MaxCharacters int `yaml:"max_characters,omitempty" json:"max_characters,omitempty"`
	// Instructions and Speed accept those optional speech fields.
	// Instruction characters are billed like input. Enable Speed only for an
	// upstream that bills characters: slow speech is longer, not dearer.
	// The same goes for Instructions, which can ask for slow speech.
	Instructions bool `yaml:"instructions,omitempty" json:"instructions,omitempty"`
	Speed        bool `yaml:"speed,omitempty" json:"speed,omitempty"`

	// MaxAudioSeconds caps what one transcription can be billed for
	// (default 7200). Every transcription upstream must report the length of
	// the audio, as duration or usage.seconds: a job without it is refunded.
	MaxAudioSeconds int `yaml:"max_audio_s,omitempty" json:"max_audio_s,omitempty"`
	// RequestVerboseJSON asks the upstream for verbose_json whatever the
	// caller asked for, for one that reports the length only there.
	RequestVerboseJSON bool `yaml:"request_verbose_json,omitempty" json:"request_verbose_json,omitempty"`

	// MaxSessionSeconds ends a realtime session (default 1800, max 3600).
	MaxSessionSeconds int `yaml:"max_session_s,omitempty" json:"max_session_s,omitempty"`
	// MaxTokensPerMinute is what one billed minute covers on an upstream that
	// bills tokens (required for one, because the buyer pays per second). A
	// session that uses tokens faster is billed the seconds that cover them,
	// and ends when it passes the allowance of the time it has held. 0 means
	// the upstream bills time. All tokens count the same, so price the second
	// for the dearest kind, and set at least the model's context plus maximum
	// output: a session can overshoot by one response.
	MaxTokensPerMinute int64 `yaml:"max_tokens_per_minute,omitempty" json:"max_tokens_per_minute,omitempty"`
	// InputTranscriptionModel is the upstream model that transcribes the
	// caller's audio when a session asks for it. Empty refuses the option.
	InputTranscriptionModel string `yaml:"input_transcription_model,omitempty" json:"input_transcription_model,omitempty"`
	// InputImages accepts inline images in a realtime conversation.
	InputImages bool `yaml:"input_images,omitempty" json:"input_images,omitempty"`
}

const (
	// MaxAudioCharacters, MaxAudioSeconds and MaxRealtimeSessionSeconds stay
	// inside the coordinator's per-hold unit limits. MaxAudioCharacters also
	// bounds how long one delivery can hold a job slot.
	MaxAudioCharacters        = 10_000
	MaxAudioSeconds           = 6 * 3600
	MaxRealtimeSessionSeconds = 3600

	defaultAudioCharacters        = 4096
	defaultAudioSeconds           = 7200
	defaultRealtimeSessionSeconds = 1800

	// DefaultAudioJobConcurrency bounds speech and transcription jobs per
	// gateway instance (a transcription holds up to 25 MiB of audio).
	DefaultAudioJobConcurrency = 8
	MaxAudioJobConcurrency     = 16
	DefaultRealtimeSessions    = 32
	MaxRealtimeSessions        = 128
)

var (
	audioVoiceRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
	audioPathRE  = regexp.MustCompile(`^(/[A-Za-z0-9._-]+)+$`)
	audioFormats = []string{"mp3", "opus", "aac", "flac", "wav", "pcm"}
)

func (m RouterBackendAudioModelConfig) IsRestricted() bool { return len(m.AllowedAccounts) > 0 }

func (m RouterBackendAudioModelConfig) AllowsAccount(accountID string) bool {
	return allowsMediaAccount(m.AllowedAccounts, accountID)
}

func positiveOr(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}

func (m RouterBackendAudioModelConfig) Timeout() int {
	return positiveOr(m.TimeoutSeconds, defaultImageModelTimeoutSeconds)
}

func (m RouterBackendAudioModelConfig) CharacterLimit() int {
	return positiveOr(m.MaxCharacters, defaultAudioCharacters)
}

func (m RouterBackendAudioModelConfig) AudioSecondsLimit() int {
	return positiveOr(m.MaxAudioSeconds, defaultAudioSeconds)
}

func (m RouterBackendAudioModelConfig) SessionSecondsLimit() int {
	return positiveOr(m.MaxSessionSeconds, defaultRealtimeSessionSeconds)
}

func (m RouterBackendAudioModelConfig) HasVoice(v string) bool  { return containsToken(m.Voices, v) }
func (m RouterBackendAudioModelConfig) HasFormat(f string) bool { return containsToken(m.Formats, f) }

// UpstreamPath returns the effective request path of one of m's upstreams.
func (m RouterBackendAudioModelConfig) UpstreamPath(u RouterBackendAudioUpstreamConfig) string {
	switch {
	case u.Path != "":
		return u.Path
	case m.Kind == AudioKindSpeech:
		return "/v1/audio/speech"
	case m.Kind == AudioKindTranscription:
		return "/v1/audio/transcriptions"
	}
	return "/v1/realtime"
}

// AudioJobConcurrency is the effective speech and transcription job cap.
func (rb RouterBackendConfig) AudioJobConcurrency() int {
	return positiveOr(rb.AudioMaxConcurrency, DefaultAudioJobConcurrency)
}

// RealtimeSessionLimit is the effective realtime session cap.
func (rb RouterBackendConfig) RealtimeSessionLimit() int {
	return positiveOr(rb.RealtimeMaxSessions, DefaultRealtimeSessions)
}

// ValidateRouterBackendAudioModels fails closed on anything the voice
// handlers or the media billing lane could misread.
func ValidateRouterBackendAudioModels(rb RouterBackendConfig) error {
	if rb.AudioMaxConcurrency < 0 || rb.AudioMaxConcurrency > MaxAudioJobConcurrency {
		return fmt.Errorf("router_backend.audio_max_concurrency must be in [0, %d]", MaxAudioJobConcurrency)
	}
	if rb.RealtimeMaxSessions < 0 || rb.RealtimeMaxSessions > MaxRealtimeSessions {
		return fmt.Errorf("router_backend.realtime_max_sessions must be in [0, %d]", MaxRealtimeSessions)
	}
	seen := map[string]bool{}
	for _, m := range rb.ImageModels {
		for _, k := range append([]string{m.ID}, m.Aliases...) {
			seen[strings.ToLower(strings.TrimSpace(k))] = true
		}
	}
	for _, m := range rb.VideoModels {
		for _, k := range append([]string{m.ID}, m.Aliases...) {
			seen[strings.ToLower(strings.TrimSpace(k))] = true
		}
	}
	for i, m := range rb.AudioModels {
		field := fmt.Sprintf("router_backend.audio_models[%d]", i)
		id := strings.TrimSpace(m.ID)
		if id == "" || id != m.ID || id != strings.ToLower(id) || IsPoolModelID(id) {
			return fmt.Errorf("%s.id must be a lowercase trimmed model id", field)
		}
		for _, k := range append([]string{id}, m.Aliases...) {
			k = strings.ToLower(strings.TrimSpace(k))
			if k == "" || strings.HasPrefix(k, "malibu/") || k == "default" {
				return fmt.Errorf("%s: model id or alias %q is reserved or empty", field, k)
			}
			if seen[k] {
				return fmt.Errorf("%s: model id or alias %q is used twice", field, k)
			}
			seen[k] = true
		}
		if len(m.Upstreams) == 0 {
			return fmt.Errorf("%s.upstreams must list at least one upstream", field)
		}
		for j, u := range m.Upstreams {
			uf := fmt.Sprintf("%s.upstreams[%d]", field, j)
			if err := validateRouterBackendURL(u.BaseURL, uf+".base_url"); err != nil {
				return err
			}
			if strings.TrimSpace(u.APIKey) == "" || strings.TrimSpace(u.UpstreamID) == "" {
				return fmt.Errorf("%s needs api_key and upstream_id", uf)
			}
			if u.Path != "" && !audioPathRE.MatchString(u.Path) {
				return fmt.Errorf("%s.path must be a plain absolute path", uf)
			}
		}
		for _, v := range m.Voices {
			if !audioVoiceRE.MatchString(v) {
				return fmt.Errorf("%s.voices: %q is not a valid voice name", field, v)
			}
		}
		for _, lim := range []struct {
			name     string
			v, limit int
		}{
			{"timeout_s", m.TimeoutSeconds, MaxImageModelTimeoutSeconds},
			{"max_characters", m.MaxCharacters, MaxAudioCharacters},
			{"max_audio_s", m.MaxAudioSeconds, MaxAudioSeconds},
			{"max_session_s", m.MaxSessionSeconds, MaxRealtimeSessionSeconds},
		} {
			if lim.v < 0 || lim.v > lim.limit {
				return fmt.Errorf("%s.%s must be in [0, %d]", field, lim.name, lim.limit)
			}
		}
		if m.MaxTokensPerMinute < 0 {
			return fmt.Errorf("%s.max_tokens_per_minute must be >= 0", field)
		}
		// An option of another kind is a mistake, never silently ignored.
		speechOnly := len(m.Formats) > 0 || m.MaxCharacters != 0 || m.Instructions || m.Speed
		transcriptionOnly := m.MaxAudioSeconds != 0 || m.RequestVerboseJSON
		realtimeOnly := m.MaxSessionSeconds != 0 || m.MaxTokensPerMinute != 0 || m.InputTranscriptionModel != "" || m.InputImages
		switch m.Kind {
		case AudioKindSpeech:
			if realtimeOnly || transcriptionOnly {
				return fmt.Errorf("%s: speech models take no transcription or realtime options", field)
			}
			if len(m.Voices) == 0 || len(m.Formats) == 0 {
				return fmt.Errorf("%s: speech models need voices and formats", field)
			}
			for _, f := range m.Formats {
				if !containsToken(audioFormats, f) {
					return fmt.Errorf("%s.formats: %q must be one of %s", field, f, strings.Join(audioFormats, ", "))
				}
			}
		case AudioKindTranscription:
			if speechOnly || realtimeOnly || len(m.Voices) > 0 {
				return fmt.Errorf("%s: transcription models take no speech or realtime options", field)
			}
		case AudioKindRealtime:
			if speechOnly || transcriptionOnly || m.TimeoutSeconds != 0 {
				return fmt.Errorf("%s: realtime models take no speech or transcription options", field)
			}
			// Without a list a caller could name a custom voice of the
			// operator's upstream account.
			if len(m.Voices) == 0 {
				return fmt.Errorf("%s: realtime models need voices", field)
			}
		default:
			return fmt.Errorf("%s.kind must be speech, transcription or realtime", field)
		}
		if err := validateMediaAllowedAccounts(m.AllowedAccounts, field+".allowed_accounts"); err != nil {
			return err
		}
	}
	return nil
}
