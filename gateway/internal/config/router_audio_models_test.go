package config

import (
	"strings"
	"testing"
)

func TestValidateRouterBackendAudioModels(t *testing.T) {
	up := []RouterBackendAudioUpstreamConfig{{BaseURL: "https://voice.example", APIKey: "k", UpstreamID: "u"}}
	speech := func() RouterBackendAudioModelConfig {
		return RouterBackendAudioModelConfig{ID: "v/tts", Kind: AudioKindSpeech, Upstreams: up, Voices: []string{"Alloy"}, Formats: []string{"mp3"}}
	}
	live := func() RouterBackendAudioModelConfig {
		return RouterBackendAudioModelConfig{ID: "v/live", Kind: AudioKindRealtime, Upstreams: up, Voices: []string{"Alloy"}}
	}
	stt := RouterBackendAudioModelConfig{ID: "v/stt", Kind: AudioKindTranscription, Upstreams: up}
	if err := ValidateRouterBackendAudioModels(RouterBackendConfig{AudioModels: []RouterBackendAudioModelConfig{speech(), live(), stt}}); err != nil {
		t.Fatal(err)
	}
	edit := func(m RouterBackendAudioModelConfig, f func(*RouterBackendAudioModelConfig)) RouterBackendConfig {
		f(&m)
		return RouterBackendConfig{AudioModels: []RouterBackendAudioModelConfig{m}}
	}
	type M = RouterBackendAudioModelConfig
	for want, rb := range map[string]RouterBackendConfig{
		"kind must be":          edit(speech(), func(m *M) { m.Kind = "tts" }),
		"at least one upstream": edit(speech(), func(m *M) { m.Upstreams = nil }),
		"needs api_key": edit(speech(), func(m *M) {
			m.Upstreams = []RouterBackendAudioUpstreamConfig{{BaseURL: "https://x.example", UpstreamID: "u"}}
		}),
		"need voices and formats": edit(speech(), func(m *M) { m.Voices = nil }),
		"must be one of":          edit(speech(), func(m *M) { m.Formats = []string{"ogg"} }),
		"models need voices":      edit(live(), func(m *M) { m.Voices = nil }),
		"not a valid voice":       edit(speech(), func(m *M) { m.Voices = []string{"a b"} }),
		"max_characters must":     edit(speech(), func(m *M) { m.MaxCharacters = MaxAudioCharacters + 1 }),
		"lowercase trimmed":       edit(speech(), func(m *M) { m.ID = "V/tts" }),
		"used twice":              edit(speech(), func(m *M) { m.Aliases = []string{"v/tts"} }),
		"no transcription or":     edit(speech(), func(m *M) { m.RequestVerboseJSON = true }),
		"realtime options":        edit(speech(), func(m *M) { m.MaxSessionSeconds = 5 }),
		"max_session_s must":      edit(live(), func(m *M) { m.MaxSessionSeconds = MaxRealtimeSessionSeconds + 1 }),
		"plain absolute path": edit(live(), func(m *M) {
			m.Upstreams = []RouterBackendAudioUpstreamConfig{{BaseURL: "https://x.example", APIKey: "k", UpstreamID: "u", Path: "/a?b=c"}}
		}),
		"realtime_max_sessions": {RealtimeMaxSessions: MaxRealtimeSessions + 1},
		"\"img\" is used twice": {
			ImageModels: []RouterBackendImageModelConfig{{ID: "img"}},
			AudioModels: []RouterBackendAudioModelConfig{func() M { m := speech(); m.Aliases = []string{"IMG"}; return m }()},
		},
	} {
		if err := ValidateRouterBackendAudioModels(rb); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}
