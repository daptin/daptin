package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func buildDaptinE2ECommand(ctx context.Context, args []string) *exec.Cmd {
	command := "go"
	fullArgs := append([]string{"run", "./cmd/daptin"}, args...)
	if binary := os.Getenv("DAPTIN_E2E_BINARY"); binary != "" {
		command = binary
		fullArgs = args
	}
	return exec.CommandContext(ctx, command, fullArgs...)
}

func TestInvalidSchemaFailsClosedRealE2E(t *testing.T) {
	requireRealE2E(t)

	cases := []struct {
		name         string
		schema       string
		wantContains []string
	}{
		{
			name: "unquoted_default",
			schema: `Tables:
  - TableName: work_item
    Columns:
      - Name: status
        ColumnType: label
        DataType: varchar(40)
        DefaultValue: todo
`,
			wantContains: []string{"work_item", "status", "todo"},
		},
		{
			name: "enum_shorthand",
			schema: `Tables:
  - TableName: ticket
    Columns:
      - Name: status
        ColumnType: enum
        DataType: varchar(40)
        Options: [open, in_progress, blocked, done]
`,
			wantContains: []string{"ticket", "status", "enum Options[0]"},
		},
		{
			name: "duplicate_relation_route",
			schema: `Tables:
  - TableName: ticket
    Columns:
      - Name: title
        ColumnType: label
        DataType: varchar(200)
Relations:
  - Subject: ticket
    Relation: belongs_to
    Object: user_account
    ObjectName: assignee_id
`,
			wantContains: []string{"user_account", "/api/user_account/:id/relationships/ticket_id", "ticket_id"},
		},
	}

	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					options := reliabilityDatabase(t, backend)
					tmpDir := t.TempDir()
					if err := os.MkdirAll(filepath.Join(tmpDir, "storage"), 0o755); err != nil {
						t.Fatalf("create storage dir: %v", err)
					}
					if err := os.WriteFile(filepath.Join(tmpDir, "schema_invalid.yaml"), []byte(tc.schema), 0o600); err != nil {
						t.Fatalf("write invalid schema: %v", err)
					}
					dbPath := filepath.Join(tmpDir, "daptin.db")
					dbType := options.databaseType
					connStr := options.connectionString
					if dbType == "" {
						dbType = "sqlite3"
						connStr = dbPath
					}

					// 1. Verify -validate_schema fails with the exact diagnostic without touching the DB.
					validateCtx, cancelValidate := context.WithTimeout(context.Background(), 60*time.Second)
					defer cancelValidate()
					validateCmd := buildDaptinE2ECommand(validateCtx, []string{"-validate_schema"})
					validateCmd.Env = transportE2EEnvironment("DAPTIN_SCHEMA_FOLDER", tmpDir)
					validateOut, validateErr := validateCmd.CombinedOutput()
					if validateErr == nil {
						t.Fatalf("expected -validate_schema to exit non-zero for %s, output:\n%s", tc.name, string(validateOut))
					}
					for _, want := range tc.wantContains {
						if !strings.Contains(string(validateOut), want) {
							t.Fatalf("-validate_schema output missing %q:\n%s", want, string(validateOut))
						}
					}
					if _, statErr := os.Stat(dbPath); !os.IsNotExist(statErr) {
						t.Fatalf("-validate_schema unexpectedly created database file %s", dbPath)
					}

					// 2. Verify daptin server exits non-zero before /ping or /ready becomes reachable.
					usedPorts := make(map[int]bool, 4)
					port := freeTransportE2EPort(t, usedPorts)
					httpsPort := freeTransportE2EPort(t, usedPorts)
					olricPort := freeTransportE2EPortPair(t, usedPorts)
					baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)

					runCtx, cancelRun := context.WithTimeout(context.Background(), 90*time.Second)
					defer cancelRun()
					logs := &lockedTransportE2EBuffer{}
					cmd := buildDaptinE2ECommand(runCtx, []string{
						"-port", fmt.Sprintf("127.0.0.1:%d", port),
						"-https_port", fmt.Sprintf("127.0.0.1:%d", httpsPort),
						"-olric_bind_addr", "127.0.0.1",
						"-olric_port", fmt.Sprint(olricPort),
						"-db_type", dbType,
						"-db_connection_string", connStr,
						"-local_storage_path", filepath.Join(tmpDir, "storage"),
						"-runtime", "test",
						"-log_level", "error",
					})
					cmd.Env = transportE2EEnvironment("DAPTIN_SCHEMA_FOLDER", tmpDir)
					cmd.Stdout = logs
					cmd.Stderr = logs
					cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

					if err := cmd.Start(); err != nil {
						t.Fatalf("start daptin: %v", err)
					}
					done := make(chan error, 1)
					go func() {
						done <- cmd.Wait()
					}()
					defer func() {
						if cmd.Process != nil {
							_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
						}
					}()

					client := &http.Client{Timeout: 200 * time.Millisecond}
					var exitErr error
				waitLoop:
					for {
						select {
						case exitErr = <-done:
							break waitLoop
						case <-runCtx.Done():
							t.Fatalf("daptin did not exit on invalid schema %s:\n%s", tc.name, logs.String())
						default:
						}
						for _, probe := range []string{"/ping", "/ready"} {
							resp, err := client.Get(baseURL + probe)
							if err == nil {
								_, _ = io.Copy(io.Discard, resp.Body)
								_ = resp.Body.Close()
								t.Fatalf("invalid schema %s unexpectedly served %s with status %d\n%s", tc.name, probe, resp.StatusCode, logs.String())
							}
						}
						time.Sleep(100 * time.Millisecond)
					}
					if exitErr == nil {
						t.Fatalf("expected non-zero exit for invalid schema %s, logs:\n%s", tc.name, logs.String())
					}
					logText := logs.String()
					for _, want := range tc.wantContains {
						if !strings.Contains(logText, want) {
							t.Fatalf("startup logs for %s missing %q:\n%s", tc.name, want, logText)
						}
					}
				})
			}
		})
	}
}

func TestValidTrackerSchemaConvergesRealE2E(t *testing.T) {
	requireRealE2E(t)

	validTrackerSchema := `Tables:
  - TableName: work_item
    DefaultPermission: 16256
    Columns:
      - Name: title
        ColumnType: label
        DataType: varchar(200)
      - Name: status
        ColumnType: label
        DataType: varchar(40)
        DefaultValue: "'todo'"
  - TableName: ticket
    DefaultPermission: 16256
    Columns:
      - Name: title
        ColumnType: label
        DataType: varchar(200)
      - Name: status
        ColumnType: enum
        DataType: varchar(40)
        DefaultValue: "'open'"
        Options:
          - Value: open
            Label: Open
          - Value: in_progress
            Label: In Progress
          - Value: blocked
            Label: Blocked
          - Value: done
            Label: Done
Relations:
  - Subject: ticket
    SubjectName: assigned_tickets
    Relation: belongs_to
    Object: user_account
    ObjectName: assignee_id
`

	// Validate via CLI flag before launching servers.
	validateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(validateDir, "schema_tracker.yaml"), []byte(validTrackerSchema), 0o600); err != nil {
		t.Fatalf("write valid tracker schema: %v", err)
	}
	validateCtx, cancelValidate := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancelValidate()
	validateCmd := buildDaptinE2ECommand(validateCtx, []string{"-validate_schema"})
	validateCmd.Env = transportE2EEnvironment("DAPTIN_SCHEMA_FOLDER", validateDir)
	if out, err := validateCmd.CombinedOutput(); err != nil {
		t.Fatalf("-validate_schema failed on valid tracker schema: %v\n%s", err, string(out))
	}

	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			options := reliabilityDatabase(t, backend)
			options.schema = validTrackerSchema
			fixture := startDaptinE2E(t, options)

			readyResp, err := fixture.Client.Get(fixture.URL + "/ready")
			if err != nil {
				t.Fatalf("GET /ready failed: %v", err)
			}
			_, _ = io.Copy(io.Discard, readyResp.Body)
			_ = readyResp.Body.Close()
			if readyResp.StatusCode != http.StatusOK {
				t.Fatalf("GET /ready status = %d, want 200", readyResp.StatusCode)
			}

			admin := fixture.SignupAdmin(t)

			for _, path := range []string{"/api/work_item", "/api/ticket", "/api/user_account"} {
				req, err := http.NewRequest(http.MethodGet, fixture.URL+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+admin)
				resp, err := fixture.Client.Do(req)
				if err != nil {
					t.Fatalf("GET %s failed: %v", path, err)
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				contentType := resp.Header.Get("Content-Type")
				if resp.StatusCode != http.StatusOK || !strings.Contains(contentType, "json") {
					t.Fatalf("GET %s = %d %q %s, want 200 JSON", path, resp.StatusCode, contentType, string(body))
				}
			}

			createdID := accessGroupsE2ECreateRecord(t, fixture.Client, fixture.URL, admin, "ticket", map[string]interface{}{
				"title":  "Verify schema convergence",
				"status": "in_progress",
			})
			ticket := transportE2EGetJSON(t, fixture.Client, fixture.URL+"/api/ticket/"+createdID, admin)
			statusVal, _ := transportE2EPath(ticket, "data.attributes.status")
			if statusVal != "in_progress" {
				t.Fatalf("created ticket status = %v, want in_progress", statusVal)
			}

			req, err := http.NewRequest(http.MethodGet, fixture.URL+"/api/nonexistent_entity", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+admin)
			missingResp, err := fixture.Client.Do(req)
			if err != nil {
				t.Fatalf("GET /api/nonexistent_entity failed: %v", err)
			}
			missingBody, _ := io.ReadAll(missingResp.Body)
			_ = missingResp.Body.Close()
			missingCT := missingResp.Header.Get("Content-Type")
			if missingResp.StatusCode != http.StatusNotFound || strings.Contains(missingCT, "text/html") || !strings.Contains(missingCT, "application/json") {
				t.Fatalf("GET /api/nonexistent_entity = %d %q %s, want JSON 404", missingResp.StatusCode, missingCT, string(missingBody))
			}
		})
	}
}

func TestLongJoinTableRelationConvergesRealE2E(t *testing.T) {
	requireRealE2E(t)

	// project_milestone has_many team_member produces a 69-byte join table name:
	// project_milestone_project_milestone_id_has_team_member_team_member_id.
	longJoinSchema := `Tables:
  - TableName: project_milestone
    DefaultPermission: 16256
    Columns:
      - Name: title
        ColumnType: label
        DataType: varchar(200)
  - TableName: team_member
    DefaultPermission: 16256
    Columns:
      - Name: full_name
        ColumnType: label
        DataType: varchar(200)
Relations:
  - Subject: project_milestone
    Relation: has_many
    Object: team_member
`

	validateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(validateDir, "schema_long_join.yaml"), []byte(longJoinSchema), 0o600); err != nil {
		t.Fatalf("write long join schema: %v", err)
	}
	validateCtx, cancelValidate := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancelValidate()
	validateCmd := buildDaptinE2ECommand(validateCtx, []string{"-validate_schema"})
	validateCmd.Env = transportE2EEnvironment("DAPTIN_SCHEMA_FOLDER", validateDir)
	if out, err := validateCmd.CombinedOutput(); err != nil {
		t.Fatalf("-validate_schema failed on long join table relation: %v\n%s", err, string(out))
	}

	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var options transportE2EDaptinOptions
			if backend == "postgres" {
				if dsn := os.Getenv("DAPTIN_TEST_POSTGRES_DSN"); dsn != "" {
					options = transportE2EDaptinOptions{databaseType: "postgres", connectionString: dsn}
				} else {
					options = reliabilityDatabase(t, backend)
				}
			} else {
				options = transportE2EDaptinOptions{
					databaseType:     "sqlite3",
					connectionString: filepath.Join(t.TempDir(), "long_join.db"),
				}
			}

			firstOpts := options
			firstOpts.schema = longJoinSchema
			fixture := startDaptinE2E(t, firstOpts)

			readyResp, err := fixture.Client.Get(fixture.URL + "/ready")
			if err != nil {
				t.Fatalf("GET /ready failed: %v", err)
			}
			_, _ = io.Copy(io.Discard, readyResp.Body)
			_ = readyResp.Body.Close()
			if readyResp.StatusCode != http.StatusOK {
				t.Fatalf("GET /ready status = %d, want 200", readyResp.StatusCode)
			}

			admin := fixture.SignupAdmin(t)
			milestoneID := accessGroupsE2ECreateRecord(t, fixture.Client, fixture.URL, admin, "project_milestone", map[string]interface{}{
				"title": "Alpha Launch",
			})
			_ = accessGroupsE2ECreateRecord(t, fixture.Client, fixture.URL, admin, "team_member", map[string]interface{}{
				"full_name": "Ada Lovelace",
			})

			// Restart against the same database without schema files so the >63-byte
			// join-table relation is loaded from persisted world metadata.
			fixture.Process.stopProcess()
			restarted := startDaptinE2E(t, options)

			readyResp2, err := restarted.Client.Get(restarted.URL + "/ready")
			if err != nil {
				t.Fatalf("restarted GET /ready failed: %v", err)
			}
			_, _ = io.Copy(io.Discard, readyResp2.Body)
			_ = readyResp2.Body.Close()
			if readyResp2.StatusCode != http.StatusOK {
				t.Fatalf("restarted GET /ready status = %d, want 200", readyResp2.StatusCode)
			}

			milestone := transportE2EGetJSON(t, restarted.Client, restarted.URL+"/api/project_milestone/"+milestoneID, admin)
			titleVal, _ := transportE2EPath(milestone, "data.attributes.title")
			if titleVal != "Alpha Launch" {
				t.Fatalf("restarted project_milestone title = %v, want Alpha Launch", titleVal)
			}
		})
	}
}
