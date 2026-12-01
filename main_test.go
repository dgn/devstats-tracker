package main

import "testing"

func TestResolveLogin(t *testing.T) {
	if _, _, err := resolveLogin(options{userSet: true, user: ""}); err == nil {
		t.Error("expected an error for an empty -user")
	}
	if _, _, err := resolveLogin(options{userSet: true, user: "bad login"}); err == nil {
		t.Error("expected an error for an invalid login")
	}
	login, source, err := resolveLogin(options{userSet: true, user: "octocat"})
	if err != nil || login != "octocat" || source != "-user" {
		t.Errorf("resolveLogin = %q, %q, %v", login, source, err)
	}
}

func TestResolveLoginFromEnv(t *testing.T) {
	t.Setenv("GITHUB_USER", "octocat")
	login, source, err := resolveLogin(options{})
	if err != nil || login != "octocat" || source != "GITHUB_USER" {
		t.Errorf("resolveLogin = %q, %q, %v", login, source, err)
	}
}
