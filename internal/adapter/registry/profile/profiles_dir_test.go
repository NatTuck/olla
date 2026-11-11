package profile

import "testing"

func TestProfilesDir(t *testing.T) {
	t.Setenv("OLLA_PROFILES_DIR", "")
	if got := ProfilesDir(); got != "./config/profiles" {
		t.Errorf("default = %q, want ./config/profiles", got)
	}

	t.Setenv("OLLA_PROFILES_DIR", "/etc/olla/profiles")
	if got := ProfilesDir(); got != "/etc/olla/profiles" {
		t.Errorf("override = %q, want /etc/olla/profiles", got)
	}

	// Whitespace-only is not a path.
	t.Setenv("OLLA_PROFILES_DIR", "   ")
	if got := ProfilesDir(); got != "./config/profiles" {
		t.Errorf("blank override = %q, want the default", got)
	}
}
