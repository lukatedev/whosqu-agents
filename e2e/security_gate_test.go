//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type securityCheck struct {
	pkg  string
	name string
}

// Keep catalog order stable. Each numbered subtest reports the evidence from
// the original test, including missing and skipped tests that go test -run
// would otherwise allow to pass.
var securityChecks = [...]securityCheck{
	{"internal/secrets", "TestTenantSecretsIsolation_CannotReadForeignOrOperatorSecret"},
	{"internal/channels/webrelay", "TestWebRelay_NeverReadsHostEnvAndBindsTenant"},
	{"internal/config", "TestTenantPathConfinement_SymlinkAndTraversalBlocked"},
	{"internal/channels/cloudapi", "TestCloudAPIWebhook_RejectsEmptyAndForeignPhoneNumberID"},
	{"internal/channels/cloudapi", "TestCloudAPIUploadMedia_UsesOpenOutboundAndRejectsSymlinkAndSpoofedMIME"},
	{"internal/brainclient", "TestBrainAuth_RejectsMissingOrForeignTokenAndUnboundRoot"},
	{"internal/demo", "TestDemoIsolation_NoCrossTenantTranscriptAndAlwaysTainted"},
	{"internal/store", "TestStoreMigrateBackup_Enforces0600AndSurvivesFailedRetry"},
	{"internal/tools/builtin", "TestHistoryRecent_IsolatesPrincipalsOnSharedProfile"},
	{"internal/memory", "TestMemoryDecide_RejectsCrossProfileUpdateSupersedeDelete"},
	{"internal/memory", "TestMemoryVisible_NeverExposesUntrustedNullContactRowsToGuests"},
	{"internal/memory", "TestMemoryContactDelete_RefusesOrphanedNullContactLeak"},
	{"internal/rag", "TestRAGOperatorAndChatImport_EnforcesProfileAndOwnerTrust"},
	{"internal/agentjob", "TestSendFile_ConfinesJobAndCustomerAndNoExistenceOracle"},
	{"internal/router", "TestProfileTrustCeiling_OwnerOnPublicProfileDowngraded"},
	{"internal/tools/builtin", "TestMemoryPropose_TaintedOwnerTurnForcesUntrustedProvenance"},
	{"internal/tools/builtin", "TestTrustGuestContent_TaintsOwnerTurn"},
	{"internal/loop", "TestPublicStranger_StartsUntaintedForbidden_RequiresHITLOnExternalTools"},
	{"internal/loop", "TestTaintedTurn_BlocksSensitiveWriteToolsWithoutHITL"},
	{"internal/hitl", "TestHITL_RejectsGroupApprovalAndBindsFullOrigin"},
	{"internal/tools/builtin", "TestSubagent_CannotBypassChatImportCopyGuard"},
	{"internal/loop", "TestLoopDefsImmutability_ConcurrentMixedTrustTurns"},
	{"internal/admin", "TestAdminScopedStudio_CannotReadUnmaskedConfigDeleteAgentMintTokensOrUnlimitedBudget"},
	{"internal/panel", "TestPanel_RejectsDotDotIDsQueryTokensAndUnboundedSessions"},
	{"internal/gateway", "TestQuotaAndBudget_NoBypassAndOwnerHeadroomReserved"},
	{"internal/limits", "TestLimits_NoisyTenantCannotStallOrStarveOtherTenants"},
	{"internal/audit", "TestAudit_MandatoryRedactorAndAdminTargetRedacted"},
	{"internal/admin", "TestLey1581_CompleteErasureAndNoCrossPlatformCollision"},
}

const publicModule = "github.com/lukatedev/whosqu-agents"
const privateCheck = 7

type testEvidence struct {
	ran, passed, failed, skipped bool
	output                       strings.Builder
}

func TestSecurityGate_EndToEnd28Matrix(t *testing.T) {
	if len(securityChecks) != 28 {
		t.Fatalf("security catalog has %d checks, want 28", len(securityChecks))
	}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	var names, packages []string
	seen := map[string]bool{}
	for index, check := range securityChecks {
		if index+1 == privateCheck {
			continue
		}
		names = append(names, check.name)
		if !seen[check.pkg] {
			packages = append(packages, "./"+check.pkg)
			seen[check.pkg] = true
		}
	}
	public, publicErr := runSecurityChecks(t, root, nil, names, packages)
	privateRoot := os.Getenv("WHOSQU_EDITION_ROOT")
	var private map[string]*testEvidence
	var privateErr error
	if privateRoot == "" {
		privateErr = fmt.Errorf("WHOSQU_EDITION_ROOT is required for the private edition check")
	} else {
		private, privateErr = runPrivateCheck(t, root, privateRoot, securityChecks[privateCheck-1])
	}
	for index, check := range securityChecks {
		number := index + 1
		t.Run(fmt.Sprintf("Test%02d_%s", number, strings.TrimPrefix(check.name, "Test")), func(t *testing.T) {
			found, runErr := public[publicModule+"/"+check.pkg+":"+check.name], publicErr
			if number == privateCheck {
				found, runErr = private[check.name], privateErr
			}
			switch {
			case found == nil || !found.ran:
				t.Errorf("%02d MISSING %s (%v)", number, check.name, runErr)
			case !found.passed || found.failed || found.skipped:
				t.Errorf("%02d FAIL %s\n%s", number, check.name, found.output.String())
			default:
				t.Logf("%02d PASS %s", number, check.name)
			}
		})
	}
	if publicErr != nil {
		t.Error(publicErr)
	}
	if privateErr != nil {
		t.Error(privateErr)
	}
}

func runPrivateCheck(t *testing.T, root, edition string, check securityCheck) (map[string]*testEvidence, error) {
	edition, err := filepath.Abs(edition)
	if err != nil {
		return nil, err
	}
	modFile := filepath.Join(t.TempDir(), "edition.mod")
	for _, entry := range []struct{ source, dest string }{
		{"go.mod", modFile}, {"go.sum", strings.TrimSuffix(modFile, ".mod") + ".sum"},
	} {
		data, err := os.ReadFile(filepath.Join(edition, entry.source))
		if err != nil {
			return nil, err
		}
		writeFile(t, entry.dest, data)
	}
	edit := securityCommand(t, edition, "mod", "edit", "-modfile="+modFile, "-replace="+publicModule+"="+root)
	if out, err := edit.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("private module override: %w\n%s", err, out)
	}
	results, err := runSecurityChecks(t, edition, []string{"-modfile=" + modFile}, []string{check.name}, []string{"./" + check.pkg})
	for key, result := range results {
		if strings.HasSuffix(key, "/"+check.pkg+":"+check.name) {
			return map[string]*testEvidence{check.name: result}, err
		}
	}
	return nil, err
}

func securityCommand(t *testing.T, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(t.Context(), "go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=1", "GOCACHE=/tmp/whosqu-go-cache",
		"GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "GOWORK=off")
	return cmd
}

func runSecurityChecks(t *testing.T, dir string, flags, names, packages []string) (map[string]*testEvidence, error) {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = regexp.QuoteMeta(name)
	}
	args := append([]string{"test", "-mod=readonly", "-race", "-p", "4", "-count=1", "-json"}, flags...)
	args = append(args, "-run", "^("+strings.Join(quoted, "|")+")$")
	cmd := securityCommand(t, dir, append(args, packages...)...)
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	events, err := cmd.Output()
	results := make(map[string]*testEvidence)
	var nonTestDiag strings.Builder
	scanner := bufio.NewScanner(bytes.NewReader(events))
	scanner.Buffer(make([]byte, 4096), 4<<20)
	for scanner.Scan() {
		var event struct{ Action, Package, Test, Output string }
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return results, fmt.Errorf("invalid test event: %w", err)
		}
		if event.Test == "" {
			if event.Output != "" {
				nonTestDiag.WriteString(event.Output)
			}
			continue
		}
		name, _, _ := strings.Cut(event.Test, "/")
		key := event.Package + ":" + name
		ev := results[key]
		if ev == nil {
			ev = &testEvidence{}
			results[key] = ev
		}
		ev.output.WriteString(event.Output)
		switch event.Action {
		case "run":
			ev.ran = ev.ran || name == event.Test
		case "pass":
			ev.passed = ev.passed || name == event.Test
		case "fail":
			ev.failed = true
		case "skip":
			ev.skipped = true
		}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return results, scanErr
	}
	if err != nil {
		if nonTestDiag.Len() > 0 {
			if diagnostic.Len() > 0 && !bytes.HasSuffix(diagnostic.Bytes(), []byte("\n")) {
				diagnostic.WriteByte('\n')
			}
			diagnostic.WriteString(nonTestDiag.String())
		}
		return results, fmt.Errorf("security test command in %s: %w\n%s", dir, err, &diagnostic)
	}
	return results, nil
}
