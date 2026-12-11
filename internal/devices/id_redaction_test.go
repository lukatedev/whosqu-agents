package devices

import (
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/audit"
)

// New device ids must survive the mandatory audit redactor so audit rows can name the device.
func TestDeviceID_SurvivesAuditRedaction(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 5000; i++ {
		d, _ := e.pairDevice(t, RoleStudio, "", "read")
		if got := audit.Redact(d.ID); got != d.ID {
			t.Fatalf("audit redaction changed device id %q -> %q", d.ID, got)
		}
		if len(d.ID) != len("dev_")+deviceIDLetters {
			t.Fatalf("unexpected id length: %q", d.ID)
		}
	}
}
