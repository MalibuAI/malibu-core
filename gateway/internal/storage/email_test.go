package storage

import (
	"reflect"
	"testing"
)

func TestCanonicalEmail(t *testing.T) {
	for in, want := range map[string]string{
		"John.Doe+x@GoogleMail.com": "johndoe@gmail.com",
		"j.o.h.n@gmail.com":         "john@gmail.com",
		"Alice+tag@corp-mail.io":    "alice@corp-mail.io",
		"a.b@corp-mail.io":          "a.b@corp-mail.io",
	} {
		if got := CanonicalEmail(in); got != want {
			t.Errorf("CanonicalEmail(%q)=%q want %q", in, got, want)
		}
	}
	if got := DomainsForCanonicalEmail("john@gmail.com"); !reflect.DeepEqual(got, []string{"gmail.com", "googlemail.com"}) {
		t.Errorf("gmail domains=%v", got)
	}
	if got := DomainsForCanonicalEmail("a@corp-mail.io"); !reflect.DeepEqual(got, []string{"corp-mail.io"}) {
		t.Errorf("domains=%v", got)
	}
	if got := DomainsForCanonicalEmail("nodomain"); got != nil {
		t.Errorf("domains=%v", got)
	}
}
