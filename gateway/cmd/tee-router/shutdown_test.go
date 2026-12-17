package main

import (
	"testing"
	"time"
)

func TestParseShutdownDrain(t *testing.T) {
	cases := []struct {
		name    string
		flag    string
		env     string
		want    time.Duration
		wantErr bool
	}{
		{name: "default", want: defaultShutdownDrain},
		{name: "env", env: "45", want: 45 * time.Second},
		{name: "flag wins over env", flag: "30", env: "45", want: 30 * time.Second},
		{name: "whitespace", env: " 45 ", want: 45 * time.Second},
		{name: "max", flag: "360", want: 360 * time.Second},
		{name: "zero", flag: "0", wantErr: true},
		{name: "negative", env: "-5", wantErr: true},
		{name: "over max", flag: "361", wantErr: true},
		{name: "duration syntax refused", env: "45s", wantErr: true},
		{name: "garbage", env: "abc", wantErr: true},
		{name: "duration overflow wraps small", env: "18446744074", wantErr: true},
		{name: "duration overflow wraps negative", flag: "9223372037", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseShutdownDrain(tc.flag, tc.env)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got %v", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestDefaultShutdownDrainUnchanged(t *testing.T) {
	if defaultShutdownDrain != 15*time.Second {
		t.Fatalf("default drain changed to %v; deployments rely on the 15 s default until they set %s", defaultShutdownDrain, envShutdownDrain)
	}
}
