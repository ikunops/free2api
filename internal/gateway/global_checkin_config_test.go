package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultGlobalCheckinSchedule(t *testing.T) {
	c := Default()
	if err := c.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if len(c.Schedule.GlobalCheckinHours) != 1 || c.Schedule.GlobalCheckinHours[0] != 0 {
		t.Errorf("global_checkin_hours=%v want [0]", c.Schedule.GlobalCheckinHours)
	}
	if c.Schedule.GlobalCheckinMinute != 30 {
		t.Errorf("global_checkin_minute=%d want 30", c.Schedule.GlobalCheckinMinute)
	}
	if !c.Schedule.GlobalCheckinEnabled {
		t.Error("global_checkin_enabled must default true")
	}
}

func TestLoadGlobalCheckinSchedule(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	os.WriteFile(fp, []byte(`{"schedule":{"global_checkin_hours":[3],"global_checkin_minute":45,"global_checkin_enabled":false}}`), 0o600)
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Schedule.GlobalCheckinHours) != 1 || c.Schedule.GlobalCheckinHours[0] != 3 {
		t.Errorf("global_checkin_hours=%v want [3]", c.Schedule.GlobalCheckinHours)
	}
	if c.Schedule.GlobalCheckinMinute != 45 {
		t.Errorf("global_checkin_minute=%d want 45", c.Schedule.GlobalCheckinMinute)
	}
	if c.Schedule.GlobalCheckinEnabled {
		t.Error("global_checkin_enabled want false")
	}
}

func TestLoadRejectsInvalidGlobalCheckinMinute(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	os.WriteFile(fp, []byte(`{"schedule":{"global_checkin_minute":60}}`), 0o600)
	_, err := Load(fp)
	if err == nil {
		t.Fatal("want error for minute=60")
	}
	if !strings.Contains(err.Error(), "global_checkin_minute") {
		t.Errorf("error %q should mention global_checkin_minute", err.Error())
	}
}

func TestLoadLegacyConfigKeepsGlobalCheckinOn(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	os.WriteFile(fp, []byte(`{"listen":":7864","schedule":{"checkin_enabled":true}}`), 0o600)
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Schedule.GlobalCheckinEnabled {
		t.Error("legacy config without global keys should keep global checkin enabled")
	}
	if c.Schedule.GlobalCheckinMinute != 30 {
		t.Errorf("global_checkin_minute=%d want 30", c.Schedule.GlobalCheckinMinute)
	}
}
