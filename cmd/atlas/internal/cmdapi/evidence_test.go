// Copyright 2021-present The Atlas Authors. All rights reserved.
// This source code is licensed under the Apache 2.0 license found
// in the LICENSE file in the root directory of this source tree.

package cmdapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func evidenceFlagsForTest(dir string) fanoutFlags {
	return fanoutFlags{evidenceDir: dir, releaseImageDigest: "sha256:" + strings.Repeat("1", 64), contractDigest: "sha256:" + strings.Repeat("2", 64), contractVersion: 1, globalArtifactDigest: strings.Repeat("3", 64), tenantArtifactDigest: strings.Repeat("4", 64), normalizedSchemaIdentity: "normalized-v1", atlasGeneration: 7, observedGeneration: 7}
}

func TestEvidenceIsRedactedAndWriteOnce(t *testing.T) {
	dir := t.TempDir()
	f := evidenceFlagsForTest(dir)
	report := fanoutReport{Version: "atlas.schema.apply.fanout/v1", Cohort: "cohort-1"}
	e, err := evidenceFromFanout(f, report, []fanoutPlan{{Target: "target-abcdef123456", Status: "success", SQL: []string{"CREATE TABLE users (password text)"}}})
	require.NoError(t, err)
	store := FileEvidenceStore{Root: dir}
	path, err := store.Publish(context.Background(), e)
	require.NoError(t, err)
	_, err = store.Publish(context.Background(), e)
	require.Error(t, err, "a run identifier is immutable")
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(b), "CREATE TABLE")
	require.NotContains(t, string(b), "password")
	require.NotContains(t, string(b), "mysql://")
	got, err := store.Inspect(e.RunID)
	require.NoError(t, err)
	require.Equal(t, e.Identity, got.Identity)
	require.FileExists(t, path+".retention")
}

func TestEvidenceEnvironmentProductionAndValidation(t *testing.T) {
	dir := t.TempDir()
	f := evidenceFlagsForTest(dir)
	report := fanoutReport{Version: "atlas.schema.apply.fanout/v1", Cohort: "cohort-prod"}
	// Default stays canary for existing callers.
	e, err := evidenceFromFanout(f, report, []fanoutPlan{{Target: "target-abcdef123456", Status: "success"}})
	require.NoError(t, err)
	require.Equal(t, "canary", e.Identity.Environment)
	require.NoError(t, validateEvidence(e))
	// Production identity validates too.
	f.evidenceEnvironment = "production"
	e, err = evidenceFromFanout(f, report, []fanoutPlan{{Target: "target-abcdef123456", Status: "success"}})
	require.NoError(t, err)
	require.Equal(t, "production", e.Identity.Environment)
	require.NoError(t, validateEvidence(e))
	// Unknown environments are rejected at input validation and evidence validation.
	f.evidenceEnvironment = "qa"
	require.ErrorContains(t, validateEvidenceInputs(f), "--evidence-environment must be canary or production")
	e.Identity.Environment = "qa"
	require.Error(t, validateEvidence(e))
}

func TestEvidencePublishProductionEnvironment(t *testing.T) {
	dir := t.TempDir()
	descriptor := filepath.Join(dir, "contract.json")
	require.NoError(t, os.WriteFile(descriptor, []byte(`{"contract_version":1}`), 0600))
	digest := sha256.Sum256([]byte(`{"contract_version":1}`))
	reportPath := filepath.Join(dir, "report.json")
	report := fanoutReport{Version: "atlas.schema.apply.fanout/v1", Cohort: "cohort-prod", RunID: "completed-run-1", Plans: []fanoutPlan{{Target: "target-abcdef123456", Status: "success"}}}
	b, err := json.Marshal(report)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(reportPath, b, 0600))
	cmd := schemaCmd()
	cmd.AddCommand(schemaEvidenceCmd())
	s, err := runCmd(cmd, "evidence", "publish",
		"--report", reportPath,
		"--evidence-dir", filepath.Join(dir, "store"),
		"--evidence-environment", "production",
		"--release-image-digest", "sha256:"+strings.Repeat("1", 64),
		"--contract-digest", "sha256:"+hex.EncodeToString(digest[:]),
		"--contract-version", "1",
		"--contract-descriptor", descriptor,
		"--global-artifact-digest", strings.Repeat("3", 64),
		"--tenant-artifact-digest", strings.Repeat("4", 64),
		"--normalized-schema-identity", "normalized-v1",
		"--current-schema-identity", "normalized-v1",
		"--atlas-generation", "7",
		"--observed-generation", "7",
	)
	require.NoError(t, err)
	eb, err := os.ReadFile(strings.TrimSpace(s))
	require.NoError(t, err)
	var e AtlasEvidence
	require.NoError(t, json.Unmarshal(eb, &e))
	require.Equal(t, "production", e.Identity.Environment)
}

func TestEvidenceFailedStatesNeverClaimSuccess(t *testing.T) {
	f := evidenceFlagsForTest(t.TempDir())
	for _, status := range []string{"failed", "drifted", "cancelled"} {
		e, err := evidenceFromFanout(f, fanoutReport{Cohort: status}, []fanoutPlan{{Target: "target-abcdef123456", Status: status}})
		require.NoError(t, err)
		require.NotEqual(t, "success", e.Status)
		require.NotEqual(t, "success", e.GlobalResult)
	}
}

func TestEvidenceEmptyNoFanoutUsesJSONArrays(t *testing.T) {
	f := evidenceFlagsForTest(t.TempDir())
	f.noTenantFanout = true
	e, err := evidenceFromFanout(f, fanoutReport{Cohort: "empty"}, nil)
	require.NoError(t, err)
	b, err := json.Marshal(e)
	require.NoError(t, err)
	require.Contains(t, string(b), `"approved_targets":[]`)
	require.Contains(t, string(b), `"failed_targets":[]`)
}

func TestEvidenceSeparatedRetryPreservesOriginalCohort(t *testing.T) {
	f := evidenceFlagsForTest(t.TempDir())
	f.newEvidenceRun = true
	f.retryOf = "original-run"
	f.originalCohort = "original-cohort"
	f.originalApprovedTargets = []string{"target-aaaaaaaaaaaa", "target-bbbbbbbbbbbb", "target-cccccccccccc"}
	f.originalFailedTargets = []string{"target-cccccccccccc"}
	e, err := evidenceFromFanout(f, fanoutReport{Cohort: "retry-subset", RunID: "retry-report", RetryOf: "original-run", OriginalCohort: "original-cohort"}, []fanoutPlan{{Target: "target-cccccccccccc", Status: "success"}})
	require.NoError(t, err)
	require.Equal(t, "original-cohort", e.Identity.CohortID)
	require.Equal(t, 3, e.TenantResultCounts.Eligible)
	require.Equal(t, 3, e.TenantResultCounts.Succeeded)
}

func TestEvidenceConcurrentPublication(t *testing.T) {
	dir := t.TempDir()
	store := FileEvidenceStore{Root: dir}
	f := evidenceFlagsForTest(dir)
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e, err := evidenceFromFanout(f, fanoutReport{Cohort: "same"}, []fanoutPlan{{Target: "target-abcdef123456", Status: "no-op"}})
			if err == nil {
				_, err = store.Publish(context.Background(), e)
			}
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*", "canary", "same", "*.json"))
	require.NoError(t, err)
	require.Len(t, files, 8)
}

func TestEvidenceRejectsUnredactedValues(t *testing.T) {
	f := evidenceFlagsForTest(t.TempDir())
	e, err := evidenceFromFanout(f, fanoutReport{Cohort: "safe"}, []fanoutPlan{{Target: "mysql://user:secret@db", Status: "success"}})
	require.NoError(t, err)
	_, err = (FileEvidenceStore{Root: f.evidenceDir}).Publish(context.Background(), e)
	require.Error(t, err)

	e, err = evidenceFromFanout(f, fanoutReport{Cohort: "safe"}, []fanoutPlan{{Target: "target-abcdef123456", Status: "success"}})
	require.NoError(t, err)
	e.NormalizedSchemaIdentity = "SELECT password FROM users"
	_, err = (FileEvidenceStore{Root: f.evidenceDir}).Publish(context.Background(), e)
	require.Error(t, err)

	e.NormalizedSchemaIdentity = "password=secret"
	_, err = (FileEvidenceStore{Root: f.evidenceDir}).Publish(context.Background(), e)
	require.Error(t, err)
}

func TestEvidenceRejectsCancelledContextAndInvalidInspection(t *testing.T) {
	f := evidenceFlagsForTest(t.TempDir())
	e, err := evidenceFromFanout(f, fanoutReport{Cohort: "x"}, []fanoutPlan{{Target: "target-abcdef123456", Status: "success"}})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = (FileEvidenceStore{Root: f.evidenceDir}).Publish(ctx, e)
	require.ErrorIs(t, err, context.Canceled)
	_, err = (FileEvidenceStore{Root: f.evidenceDir}).Inspect("../secret")
	require.Error(t, err)
}

func TestEvidenceCleanupHonorsPendingPromotion(t *testing.T) {
	dir := t.TempDir()
	f := evidenceFlagsForTest(dir)
	e, err := evidenceFromFanout(f, fanoutReport{Cohort: "x"}, []fanoutPlan{{Target: "target-abcdef123456", Status: "no-op"}})
	require.NoError(t, err)
	store := FileEvidenceStore{Root: dir}
	_, err = store.Publish(context.Background(), e)
	require.NoError(t, err)
	now := e.ExpiresAt.Add(time.Hour)
	require.NoError(t, store.Cleanup(context.Background(), now, map[string]bool{e.RunID: true}))
	_, err = store.Inspect(e.RunID)
	require.NoError(t, err)
	require.NoError(t, store.Cleanup(context.Background(), now, nil))
	_, err = store.Inspect(e.RunID)
	require.ErrorIs(t, err, os.ErrNotExist)
}
