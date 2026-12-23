package config

import (
	"strings"
	"testing"
)

func TestURLPasswordWithoutUserAndSeveralHosts(t *testing.T) {
	c, err := ParseURL("redis://:p%40ss%2F@127.0.0.1:6379/2")
	if err != nil || c.User != "" || c.Password != "p@ss/" {
		t.Fatalf("%+v %v", c, err)
	}
	if back, err := ParseURL(c.FormatURL()); err != nil || back.Password != c.Password || back.User != "" {
		t.Errorf("%s reads back as %+v, %v", c.FormatURL(), back, err)
	}
	if _, err := ParseURL("mongodb://u:secret@h1:27017,h2:27017/db"); err == nil || !strings.Contains(err.Error(), "several hosts") || strings.Contains(err.Error(), "secret") {
		t.Errorf("several hosts: %v", err)
	}
}
