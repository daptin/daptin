package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/artpar/api2go-adapter/gingonic"
	"github.com/artpar/api2go/v2"
	"github.com/buraksezer/olric"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/auth"
	"github.com/daptin/daptin/server/fsm"
	"github.com/daptin/daptin/server/resource"
	"github.com/daptin/daptin/server/statementbuilder"
	"github.com/daptin/daptin/server/table_info"
	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"
)

func init() {
	gin.SetMode(gin.TestMode)
}

type noopTestDMap struct {
	olric.DMap
}

func (noopTestDMap) Get(context.Context, string) (*olric.GetResponse, error) {
	return nil, olric.ErrKeyNotFound
}

func (noopTestDMap) Put(context.Context, string, interface{}, ...olric.PutOption) error {
	return nil
}

func (noopTestDMap) Delete(context.Context, ...string) (int, error) {
	return 0, nil
}

func TestCompileAndValidateSchemaSystemModelAndExamples(t *testing.T) {
	t.Run("builtin_system_model_and_no_mutation", func(t *testing.T) {
		cfg := baseCmsConfig()
		origTables := len(cfg.Tables)
		origRelations := len(cfg.Relations)
		if err := CompileAndValidateSchema(&cfg); err != nil {
			t.Fatalf("built-in system model failed validation: %v", err)
		}
		if len(cfg.Tables) != origTables || len(cfg.Relations) != origRelations {
			t.Fatalf("CompileAndValidateSchema mutated caller config: tables %d->%d relations %d->%d",
				origTables, len(cfg.Tables), origRelations, len(cfg.Relations))
		}
	})

	exampleSchemas := []string{
		"../examples/agent/schema.yaml",
		"../examples/document-processing/schema_document_processing.yaml",
		"../examples/payment-checkout/schemas/schema_payment_checkout.yaml",
	}
	for _, relPath := range exampleSchemas {
		t.Run(filepath.Base(relPath), func(t *testing.T) {
			body, err := os.ReadFile(relPath)
			if err != nil {
				t.Fatalf("read example schema %s: %v", relPath, err)
			}
			if err := ValidateSchemaDocuments([]SchemaDocument{{Name: relPath, Body: body}}, nil); err != nil {
				t.Fatalf("official example schema %s failed validation: %v", relPath, err)
			}
		})
	}

	t.Run("builtin_table_extensions", func(t *testing.T) {
		schema := []byte(`Tables:
  - TableName: task
    Columns:
      - Name: priority_band
        ColumnType: label
        DataType: varchar(40)
        DefaultValue: "'normal'"
  - TableName: usergroup
    Columns:
      - Name: owner_account_reference
        ColumnType: label
        DataType: varchar(64)
        IsNullable: true
  - TableName: api_plan
    Columns:
      - Name: currency
        ColumnType: label
        DataType: varchar(3)
        DefaultValue: "'USD'"
`)
		if err := ValidateSchemaDocuments([]SchemaDocument{{Name: "schema_ext.yaml", Body: schema}}, nil); err != nil {
			t.Fatalf("built-in table extensions failed validation: %v", err)
		}
	})

	t.Run("validate_schema_folder_and_deduplication", func(t *testing.T) {
		dir := t.TempDir()
		schema := []byte(`Tables:
  - TableName: work_item
    Columns:
      - Name: status
        ColumnType: label
        DataType: varchar(40)
        DefaultValue: "'todo'"
`)
		if err := os.WriteFile(filepath.Join(dir, "schema_work.yaml"), schema, 0600); err != nil {
			t.Fatalf("write schema: %v", err)
		}
		if err := ValidateSchemaFolder(dir); err != nil {
			t.Fatalf("ValidateSchemaFolder failed: %v", err)
		}

		// When CWD and DAPTIN_SCHEMA_FOLDER resolve to the same directory,
		// LoadConfigFiles must deduplicate overlapping schema files.
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chdir(origWD) }()
		if err := os.Chdir(dir); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DAPTIN_SCHEMA_FOLDER", dir)

		cfg, errs := LoadConfigFiles()
		if len(errs) > 0 {
			t.Fatalf("LoadConfigFiles errors: %v", errs)
		}
		count := 0
		for _, tbl := range cfg.Tables {
			if tbl.TableName == "work_item" {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("expected deduplicated work_item table count 1, got %d", count)
		}
	})
}

func TestCompileAndValidateSchemaDefaultValues(t *testing.T) {
	t.Run("rejects_unquoted_varchar_default", func(t *testing.T) {
		schema := []byte(`Tables:
  - TableName: work_item
    Columns:
      - Name: status
        ColumnType: label
        DataType: varchar(40)
        DefaultValue: todo
`)
		err := ValidateSchemaDocuments([]SchemaDocument{{Name: "schema_bad_default.yaml", Body: schema}}, nil)
		if err == nil {
			t.Fatal("expected unquoted DefaultValue todo on varchar(40) to fail")
		}
		for _, want := range []string{"work_item", "status", "todo"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q missing %q", err.Error(), want)
			}
		}
	})

	t.Run("accepts_quoted_and_typed_defaults", func(t *testing.T) {
		schema := []byte(`Tables:
  - TableName: work_item
    Columns:
      - Name: status
        ColumnType: label
        DataType: varchar(40)
        DefaultValue: "'todo'"
      - Name: notes
        ColumnType: content
        DataType: text
        DefaultValue: "('none')"
      - Name: count
        ColumnType: measurement
        DataType: int(11)
        DefaultValue: "-1"
      - Name: ratio
        ColumnType: measurement
        DataType: decimal(10,2)
        DefaultValue: "3.14"
      - Name: active
        ColumnType: truefalse
        DataType: bool
        DefaultValue: "true"
      - Name: logged_at
        ColumnType: datetime
        DataType: timestamp
        DefaultValue: current_timestamp
      - Name: optional_label
        ColumnType: label
        DataType: varchar(40)
        IsNullable: true
        DefaultValue: "NULL"
`)
		if err := ValidateSchemaDocuments([]SchemaDocument{{Name: "schema_good_defaults.yaml", Body: schema}}, nil); err != nil {
			t.Fatalf("valid typed defaults rejected: %v", err)
		}
	})

	invalidCases := []struct {
		name      string
		columnDef string
	}{
		{
			name:      "invalid_int_default",
			columnDef: `{Name: count, ColumnType: measurement, DataType: "int(11)", DefaultValue: "abc"}`,
		},
		{
			name:      "invalid_float_default",
			columnDef: `{Name: ratio, ColumnType: measurement, DataType: "decimal(10,2)", DefaultValue: "not_a_number"}`,
		},
		{
			name:      "invalid_bool_default",
			columnDef: `{Name: active, ColumnType: truefalse, DataType: bool, DefaultValue: "yes"}`,
		},
		{
			name:      "invalid_timestamp_default",
			columnDef: `{Name: logged_at, ColumnType: datetime, DataType: timestamp, DefaultValue: "tomorrow"}`,
		},
		{
			name:      "null_on_non_nullable",
			columnDef: `{Name: status, ColumnType: label, DataType: "varchar(40)", IsNullable: false, DefaultValue: "NULL"}`,
		},
		{
			name:      "semicolon_injection",
			columnDef: `{Name: status, ColumnType: label, DataType: "varchar(40)", DefaultValue: "'todo'; DROP TABLE work_item"}`,
		},
		{
			name:      "unbalanced_quote",
			columnDef: `{Name: status, ColumnType: label, DataType: "varchar(40)", DefaultValue: "'todo"}`,
		},
		{
			name:      "newline_in_default",
			columnDef: "{Name: status, ColumnType: label, DataType: \"varchar(40)\", DefaultValue: \"'todo\\nnext'\"}",
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			schema := []byte("Tables:\n  - TableName: work_item\n    Columns:\n      - " + tc.columnDef + "\n")
			if err := ValidateSchemaDocuments([]SchemaDocument{{Name: "schema_case.yaml", Body: schema}}, nil); err == nil {
				t.Fatalf("expected %s to be rejected", tc.name)
			}
		})
	}
}

func TestCompileAndValidateSchemaEnumOptions(t *testing.T) {
	t.Run("rejects_enum_string_shorthand_with_table_and_column", func(t *testing.T) {
		schema := []byte(`Tables:
  - TableName: ticket
    Columns:
      - Name: status
        ColumnType: enum
        DataType: varchar(40)
        Options: [open, in_progress, blocked, done]
`)
		err := ValidateSchemaDocuments([]SchemaDocument{{Name: "schema_ticket.yaml", Body: schema}}, nil)
		if err == nil {
			t.Fatal("expected enum shorthand Options to fail")
		}
		want := "schema file schema_ticket.yaml: table ticket column status: enum Options[0] must be an object with a non-empty string Value"
		if err.Error() != want {
			t.Fatalf("unexpected diagnostic:\ngot:  %q\nwant: %q", err.Error(), want)
		}
	})

	t.Run("accepts_valid_enum_options_and_default", func(t *testing.T) {
		schema := []byte(`Tables:
  - TableName: ticket
    Columns:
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
`)
		if err := ValidateSchemaDocuments([]SchemaDocument{{Name: "schema_ticket.yaml", Body: schema}}, nil); err != nil {
			t.Fatalf("valid enum schema rejected: %v", err)
		}
	})

	invalidEnumCases := []struct {
		name   string
		schema string
	}{
		{
			name: "empty_options",
			schema: `Tables:
  - TableName: ticket
    Columns:
      - Name: status
        ColumnType: enum
        DataType: varchar(40)
        Options: []
`,
		},
		{
			name: "missing_value",
			schema: `Tables:
  - TableName: ticket
    Columns:
      - Name: status
        ColumnType: enum
        DataType: varchar(40)
        Options:
          - Label: Open
`,
		},
		{
			name: "empty_value",
			schema: `Tables:
  - TableName: ticket
    Columns:
      - Name: status
        ColumnType: enum
        DataType: varchar(40)
        Options:
          - Value: ""
            Label: Empty
`,
		},
		{
			name: "uppercase_value",
			schema: `Tables:
  - TableName: ticket
    Columns:
      - Name: status
        ColumnType: enum
        DataType: varchar(40)
        Options:
          - Value: Open
            Label: Open
`,
		},
		{
			name: "duplicate_value",
			schema: `Tables:
  - TableName: ticket
    Columns:
      - Name: status
        ColumnType: enum
        DataType: varchar(40)
        Options:
          - Value: open
            Label: Open
          - Value: open
            Label: Open Again
`,
		},
		{
			name: "default_not_in_options",
			schema: `Tables:
  - TableName: ticket
    Columns:
      - Name: status
        ColumnType: enum
        DataType: varchar(40)
        DefaultValue: "'archived'"
        Options:
          - Value: open
            Label: Open
          - Value: done
            Label: Done
`,
		},
	}

	for _, tc := range invalidEnumCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateSchemaDocuments([]SchemaDocument{{Name: "schema_enum.yaml", Body: []byte(tc.schema)}}, nil); err == nil {
				t.Fatalf("expected invalid enum case %s to fail", tc.name)
			}
		})
	}
}

func TestCompileAndValidateSchemaRelationAndRouteCollisions(t *testing.T) {
	t.Run("rejects_second_ticket_user_account_relation_without_unique_subject_name", func(t *testing.T) {
		schema := []byte(`Tables:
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
`)
		err := ValidateSchemaDocuments([]SchemaDocument{{Name: "schema_collision.yaml", Body: schema}}, nil)
		if err == nil {
			t.Fatal("expected duplicate reverse relationship route collision to fail")
		}
		for _, want := range []string{"user_account", "/api/user_account/:id/relationships/ticket_id", "ticket_id"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("route collision error %q missing %q", err.Error(), want)
			}
		}
	})

	t.Run("accepts_second_ticket_user_account_relation_with_unique_subject_name", func(t *testing.T) {
		schema := []byte(`Tables:
  - TableName: ticket
    Columns:
      - Name: title
        ColumnType: label
        DataType: varchar(200)
Relations:
  - Subject: ticket
    SubjectName: assigned_tickets
    Relation: belongs_to
    Object: user_account
    ObjectName: assignee_id
`)
		if err := ValidateSchemaDocuments([]SchemaDocument{{Name: "schema_unique_rel.yaml", Body: schema}}, nil); err != nil {
			t.Fatalf("relation with unique SubjectName rejected: %v", err)
		}
	})

	invalidRelCases := []struct {
		name   string
		schema string
	}{
		{
			name: "unsupported_relation_type",
			schema: `Tables:
  - TableName: ticket
    Columns:
      - {Name: title, ColumnType: label, DataType: varchar(100)}
Relations:
  - Subject: ticket
    Relation: many_to_one
    Object: user_account
`,
		},
		{
			name: "unknown_subject",
			schema: `Relations:
  - Subject: ghost_table
    Relation: belongs_to
    Object: user_account
`,
		},
		{
			name: "unknown_object",
			schema: `Tables:
  - TableName: ticket
    Columns:
      - {Name: title, ColumnType: label, DataType: varchar(100)}
Relations:
  - Subject: ticket
    Relation: belongs_to
    Object: missing_target
`,
		},
		{
			name: "belongs_to_collides_with_existing_non_fk_column",
			schema: `Tables:
  - TableName: ticket
    Columns:
      - {Name: assignee_id, ColumnType: label, DataType: varchar(100)}
Relations:
  - Subject: ticket
    SubjectName: assigned_tickets
    Relation: belongs_to
    Object: user_account
    ObjectName: assignee_id
`,
		},
	}

	for _, tc := range invalidRelCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateSchemaDocuments([]SchemaDocument{{Name: "schema_rel.yaml", Body: []byte(tc.schema)}}, nil); err == nil {
				t.Fatalf("expected invalid relation case %s to fail", tc.name)
			}
		})
	}

	t.Run("accepts_long_join_table_relation_in_config_and_persisted_world", func(t *testing.T) {
		const joinTable = "project_milestone_project_milestone_id_has_team_member_team_member_id"
		if len(joinTable) <= 63 {
			t.Fatalf("expected join table name %q to exceed 63 bytes, got %d", joinTable, len(joinTable))
		}
		for _, relType := range []string{"has_many", "has_many_and_belongs_to_many"} {
			schema := []byte(`Tables:
  - TableName: project_milestone
    Columns:
      - {Name: title, ColumnType: label, DataType: varchar(100)}
  - TableName: team_member
    Columns:
      - {Name: full_name, ColumnType: label, DataType: varchar(100)}
Relations:
  - Subject: project_milestone
    Relation: ` + relType + `
    Object: team_member
`)
			if err := ValidateSchemaDocuments([]SchemaDocument{{Name: "schema_long_join.yaml", Body: schema}}, nil); err != nil {
				t.Fatalf("expected %s relation with %d-byte join table to validate: %v", relType, len(joinTable), err)
			}
		}

		existing := []table_info.TableInfo{
			{
				TableName: "project_milestone",
				Columns:   []api2go.ColumnInfo{{Name: "title", ColumnName: "title", ColumnType: "label", DataType: "varchar(100)"}},
				Relations: []api2go.TableRelation{
					api2go.NewTableRelation("project_milestone", "belongs_to", resource.USER_ACCOUNT_TABLE_NAME),
					api2go.NewTableRelation("project_milestone", "has_many", "usergroup"),
					api2go.NewTableRelation("project_milestone", "has_many", "team_member"),
				},
			},
			{
				TableName: "team_member",
				Columns:   []api2go.ColumnInfo{{Name: "full_name", ColumnName: "full_name", ColumnType: "label", DataType: "varchar(100)"}},
				Relations: []api2go.TableRelation{
					api2go.NewTableRelation("team_member", "belongs_to", resource.USER_ACCOUNT_TABLE_NAME),
					api2go.NewTableRelation("team_member", "has_many", "usergroup"),
				},
			},
		}
		if err := ValidateSchemaDocuments(nil, existing); err != nil {
			t.Fatalf("expected persisted user relation with %d-byte join table to pass restart validation: %v", len(joinTable), err)
		}
	})

	t.Run("persisted_long_table_default_usergroup_relation_survives_restart", func(t *testing.T) {
		existing := []table_info.TableInfo{
			{
				TableName: "conversion_document",
				Columns: []api2go.ColumnInfo{
					{Name: "title", ColumnName: "title", ColumnType: "label", DataType: "varchar(200)"},
				},
				Relations: []api2go.TableRelation{
					api2go.NewTableRelation("conversion_document", "belongs_to", resource.USER_ACCOUNT_TABLE_NAME),
					api2go.NewTableRelation("conversion_document", "has_many", "usergroup"),
				},
			},
		}
		if err := ValidateSchemaDocuments(nil, existing); err != nil {
			t.Fatalf("expected persisted long table default usergroup relation to pass restart validation: %v", err)
		}
	})
}

func TestCompileAndValidateSchemaForeignKeysCompositeActionsSMDsStreams(t *testing.T) {
	t.Run("bad_self_fk_table", func(t *testing.T) {
		cfg := baseCmsConfig()
		cfg.Tables = append(cfg.Tables, table_info.TableInfo{
			TableName: "bad_fk",
			Columns: []api2go.ColumnInfo{
				{
					Name:         "ref_id",
					ColumnName:   "ref_id",
					ColumnType:   "alias",
					DataType:     "int(11)",
					IsForeignKey: true,
					ForeignKeyData: api2go.ForeignKeyData{
						DataSource: "self",
						Namespace:  "does_not_exist",
						KeyName:    "id",
					},
				},
			},
		})
		if err := CompileAndValidateSchema(&cfg); err == nil {
			t.Fatal("expected FK referencing unknown table to fail")
		}
	})

	t.Run("bad_self_fk_column", func(t *testing.T) {
		cfg := baseCmsConfig()
		cfg.Tables = append(cfg.Tables, table_info.TableInfo{
			TableName: "bad_fk_col",
			Columns: []api2go.ColumnInfo{
				{
					Name:         "ref_id",
					ColumnName:   "ref_id",
					ColumnType:   "alias",
					DataType:     "int(11)",
					IsForeignKey: true,
					ForeignKeyData: api2go.ForeignKeyData{
						DataSource: "self",
						Namespace:  "user_account",
						KeyName:    "no_such_col",
					},
				},
			},
		})
		if err := CompileAndValidateSchema(&cfg); err == nil {
			t.Fatal("expected FK referencing unknown column to fail")
		}
	})

	t.Run("bad_composite_key_and_index", func(t *testing.T) {
		cfg := baseCmsConfig()
		cfg.Tables = append(cfg.Tables, table_info.TableInfo{
			TableName:     "bad_ck",
			Columns:       []api2go.ColumnInfo{{Name: "code", ColumnName: "code", ColumnType: "label", DataType: "varchar(40)"}},
			CompositeKeys: [][]string{{"code", "missing_col"}},
		})
		if err := CompileAndValidateSchema(&cfg); err == nil {
			t.Fatal("expected CompositeKeys referencing unknown column to fail")
		}

		cfg2 := baseCmsConfig()
		cfg2.Tables = append(cfg2.Tables, table_info.TableInfo{
			TableName:        "bad_ci",
			Columns:          []api2go.ColumnInfo{{Name: "code", ColumnName: "code", ColumnType: "label", DataType: "varchar(40)"}},
			CompositeIndexes: [][]string{{"code"}},
		})
		if err := CompileAndValidateSchema(&cfg2); err == nil {
			t.Fatal("expected CompositeIndexes with <2 columns to fail")
		}
	})

	t.Run("unknown_action_ontype_and_crud_outcome", func(t *testing.T) {
		cfg := baseCmsConfig()
		cfg.Actions = append(cfg.Actions, actionresponse.Action{
			Name:   "orphan_action",
			OnType: "no_such_entity",
		})
		if err := CompileAndValidateSchema(&cfg); err == nil {
			t.Fatal("expected action with unknown OnType to fail")
		}

		cfg2 := baseCmsConfig()
		cfg2.Actions = append(cfg2.Actions, actionresponse.Action{
			Name:   "bad_crud_outcome",
			OnType: "world",
			OutFields: []actionresponse.Outcome{
				{Type: "nonexistent_target", Method: "POST"},
			},
		})
		if err := CompileAndValidateSchema(&cfg2); err == nil {
			t.Fatal("expected action with unknown static CRUD outcome target to fail")
		}
	})

	t.Run("invalid_state_machine_descriptions", func(t *testing.T) {
		badSMDs := []fsm.LoopbookFsmDescription{
			{Name: "", InitialState: "open", Events: []fsm.LoopbackEventDesc{{Name: "close", Src: []string{"open"}, Dst: "closed"}}},
			{Name: "workflow", InitialState: "", Events: []fsm.LoopbackEventDesc{{Name: "close", Src: []string{"open"}, Dst: "closed"}}},
			{Name: "workflow", InitialState: "open", Events: nil},
			{Name: "workflow", InitialState: "draft", Events: []fsm.LoopbackEventDesc{{Name: "close", Src: []string{"open"}, Dst: "closed"}}},
		}
		for i, smd := range badSMDs {
			cfg := baseCmsConfig()
			cfg.StateMachineDescriptions = append(cfg.StateMachineDescriptions, smd)
			if err := CompileAndValidateSchema(&cfg); err == nil {
				t.Fatalf("expected invalid SMD case %d to fail", i)
			}
		}
	})

	t.Run("unknown_event_handler_entity_and_stream_collision", func(t *testing.T) {
		cfg := baseCmsConfig()
		cfg.Tables = append(cfg.Tables, table_info.TableInfo{
			TableName: "watched_item",
			Columns:   []api2go.ColumnInfo{{Name: "title", ColumnName: "title", ColumnType: "label", DataType: "varchar(100)"}},
			EventHandlers: []table_info.EventHandler{
				{
					Event:   "after:create",
					Handler: "action.execute",
					Attributes: map[string]interface{}{
						"ActionName": "notify",
						"EntityName": "missing_entity",
					},
				},
			},
		})
		if err := CompileAndValidateSchema(&cfg); err == nil {
			t.Fatal("expected action.execute EventHandler with unknown EntityName to fail")
		}

		cfg2 := baseCmsConfig()
		cfg2.Streams = append(cfg2.Streams, resource.StreamContract{
			StreamName:     "user_account",
			RootEntityName: "user_account",
		})
		if err := CompileAndValidateSchema(&cfg2); err == nil {
			t.Fatal("expected stream colliding with table route to fail")
		}

		cfg3 := baseCmsConfig()
		cfg3.Streams = append(cfg3.Streams, resource.StreamContract{
			StreamName:     "orphan_stream",
			RootEntityName: "no_such_root",
		})
		if err := CompileAndValidateSchema(&cfg3); err == nil {
			t.Fatal("expected stream referencing unknown RootEntityName to fail")
		}
	})
}

func TestFailClosedDDLRouteRegistrationAndSchemaUpload(t *testing.T) {
	t.Run("CheckAllTableStatus_and_InitialiseServerResources_fail_closed_on_ddl_error", func(t *testing.T) {
		statementbuilder.InitialiseStatementBuilder("sqlite3")
		db, err := sqlx.Open("sqlite3", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		badCfg := resource.CmsConfig{
			Tables: []table_info.TableInfo{
				{
					TableName: "broken_ddl",
					Columns: []api2go.ColumnInfo{
						{Name: "bad_col", ColumnName: "bad_col", ColumnType: "label", DataType: "varchar(40)", DefaultValue: "((invalid syntax"},
					},
				},
			},
		}
		if err := resource.CheckAllTableStatus(&badCfg, db); err == nil {
			t.Fatal("expected CheckAllTableStatus to return error on DDL failure")
		}

		initCfg := baseCmsConfig()
		initCfg.Tables = append(initCfg.Tables, table_info.TableInfo{
			TableName: "broken_init_ddl",
			Columns: []api2go.ColumnInfo{
				{Name: "bad_col", ColumnName: "bad_col", ColumnType: "label", DataType: "varchar(40)", DefaultValue: "((invalid syntax"},
			},
		})
		if err := InitialiseServerResources(&initCfg, db); err == nil {
			t.Fatal("expected InitialiseServerResources to return error on DDL failure")
		}
	})

	t.Run("AddResourcesToApi2Go_and_AddStreamsToApi2Go_fail_closed", func(t *testing.T) {
		statementbuilder.InitialiseStatementBuilder("sqlite3")
		gin.SetMode(gin.TestMode)
		oldCache := resource.OlricCache
		resource.OlricCache = noopTestDMap{}
		t.Cleanup(func() { resource.OlricCache = oldCache })

		db, err := sqlx.Open("sqlite3", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)

		initCfg := baseCmsConfig()
		if err := InitialiseServerResources(&initCfg, db); err != nil {
			t.Fatalf("InitialiseServerResources: %v", err)
		}

		router := gin.New()
		api := api2go.NewAPIWithRouting("api", api2go.NewStaticResolver("/"), gingonic.New(router))
		cruds := map[string]*resource.DbResource{}
		ms := &resource.MiddlewareSet{}

		// Empty table name must fail closed.
		if err := AddResourcesToApi2Go(api, []table_info.TableInfo{{TableName: ""}}, db, ms, nil, nil, cruds); err == nil {
			t.Fatal("expected AddResourcesToApi2Go to reject empty table name")
		}

		// Duplicate relationship route panic must be converted into a returned error.
		collidingTable := table_info.TableInfo{
			TableName:         "user_account",
			DefaultPermission: auth.DEFAULT_PERMISSION,
			Relations: []api2go.TableRelation{
				{Subject: "ticket", SubjectName: "ticket_id", Relation: "belongs_to", Object: "user_account", ObjectName: "user_account_id"},
				{Subject: "ticket", SubjectName: "ticket_id", Relation: "belongs_to", Object: "user_account", ObjectName: "assignee_id"},
			},
		}
		err = AddResourcesToApi2Go(api, []table_info.TableInfo{collidingTable}, db, ms, nil, nil, cruds)
		if err == nil {
			t.Fatal("expected AddResourcesToApi2Go to fail closed on colliding routes")
		}
		if !strings.Contains(err.Error(), "user_account") {
			t.Fatalf("expected AddResourcesToApi2Go error to mention table name, got: %v", err)
		}

		// Stream colliding with an already registered resource must fail closed.
		router2 := gin.New()
		api2 := api2go.NewAPIWithRouting("api", api2go.NewStaticResolver("/"), gingonic.New(router2))
		cruds2 := map[string]*resource.DbResource{}
		okTable := table_info.TableInfo{TableName: "ticket", DefaultPermission: auth.DEFAULT_PERMISSION}
		if err := AddResourcesToApi2Go(api2, []table_info.TableInfo{okTable}, db, ms, nil, nil, cruds2); err != nil {
			t.Fatalf("unexpected error registering ticket: %v", err)
		}
		processors := []*resource.StreamProcessor{
			resource.NewStreamProcessor(resource.StreamContract{StreamName: "ticket", RootEntityName: "ticket"}, cruds2),
		}
		if err := AddStreamsToApi2Go(api2, processors, db, ms, nil); err == nil {
			t.Fatal("expected AddStreamsToApi2Go to fail closed on colliding stream route")
		}
	})

	t.Run("schemaInstaller_rejects_invalid_uploads_without_persisting_metadata", func(t *testing.T) {
		statementbuilder.InitialiseStatementBuilder("sqlite3")
		db, err := sqlx.Open("sqlite3", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)

		configStore, err := resource.NewConfigStore(db)
		if err != nil {
			t.Fatal(err)
		}
		initCfg := baseCmsConfig()
		initCfg.Tables = append(initCfg.Tables, table_info.TableInfo{
			TableName: "ticket",
			Columns: []api2go.ColumnInfo{
				{Name: "title", ColumnName: "title", ColumnType: "label", DataType: "varchar(200)"},
			},
		})
		if err := InitialiseServerResources(&initCfg, db); err != nil {
			t.Fatalf("InitialiseServerResources: %v", err)
		}

		install := schemaInstaller(map[string]*resource.DbResource{}, configStore)

		invalidUploads := []struct {
			name string
			body string
			want string
		}{
			{
				name: "unquoted_default.yaml",
				body: `Tables:
  - TableName: bad_upload_item
    Columns:
      - Name: status
        ColumnType: label
        DataType: varchar(40)
        DefaultValue: todo
`,
				want: "bad_upload_item",
			},
			{
				name: "bad_enum.yaml",
				body: `Tables:
  - TableName: bad_upload_enum
    Columns:
      - Name: status
        ColumnType: enum
        DataType: varchar(40)
        Options: [open, done]
`,
				want: "enum Options[0]",
			},
			{
				name: "colliding_relation.yaml",
				body: `Relations:
  - Subject: ticket
    Relation: belongs_to
    Object: user_account
    ObjectName: assignee_id
`,
				want: "/api/user_account/:id/relationships/ticket_id",
			},
			{
				name: "bad_action.yaml",
				body: `Actions:
  - Name: ghost_action
    OnType: no_such_table
`,
				want: "no_such_table",
			},
		}

		for _, tc := range invalidUploads {
			t.Run(tc.name, func(t *testing.T) {
				tx, err := db.Beginx()
				if err != nil {
					t.Fatal(err)
				}
				err = install(tc.name, []byte(tc.body), tx)
				if err == nil {
					_ = tx.Rollback()
					t.Fatalf("expected invalid upload %s to fail", tc.name)
				}
				if !strings.Contains(err.Error(), tc.want) {
					_ = tx.Rollback()
					t.Fatalf("upload %s error %q missing %q", tc.name, err.Error(), tc.want)
				}
				// Even before rollback, no broken metadata must have been written to world/action.
				worlds, worldErr := resource.GetWorldTableMapBy("table_name", tx)
				if worldErr != nil {
					_ = tx.Rollback()
					t.Fatal(worldErr)
				}
				if worlds["bad_upload_item"] != nil || worlds["bad_upload_enum"] != nil {
					_ = tx.Rollback()
					t.Fatalf("invalid upload %s wrote world metadata before failing", tc.name)
				}
				_ = tx.Rollback()
			})
		}

		// Valid upload succeeds cleanly.
		tx, err := db.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		validUpload := `Tables:
  - TableName: valid_upload_item
    Columns:
      - Name: status
        ColumnType: label
        DataType: varchar(40)
        DefaultValue: "'todo'"
Relations:
  - Subject: ticket
    SubjectName: assigned_tickets
    Relation: belongs_to
    Object: user_account
    ObjectName: assignee_id
`
		if err := install("valid.yaml", []byte(validUpload), tx); err != nil {
			_ = tx.Rollback()
			t.Fatalf("valid schema upload failed: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestLongJoinTableRelationValidatesAndStarts(t *testing.T) {
	const joinTableName = "project_milestone_project_milestone_id_has_team_member_team_member_id"
	if len(joinTableName) <= 63 {
		t.Fatalf("expected join table name %q to exceed 63 bytes, got %d", joinTableName, len(joinTableName))
	}

	backends := []struct {
		name   string
		driver string
	}{
		{name: "sqlite", driver: "sqlite3"},
		{name: "postgres", driver: "postgres"},
	}

	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			var db *sqlx.DB
			var err error
			if backend.driver == "sqlite3" {
				db, err = sqlx.Open("sqlite3", ":memory:")
				if err != nil {
					t.Fatalf("open sqlite: %v", err)
				}
				defer db.Close()
				db.SetMaxOpenConns(1)
			} else {
				dsn := os.Getenv("DAPTIN_TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("set DAPTIN_TEST_POSTGRES_DSN to run PostgreSQL long join table startup test")
				}
				db, err = sqlx.Open("postgres", dsn)
				if err != nil {
					t.Fatalf("open postgres: %v", err)
				}
				defer db.Close()
				db.SetMaxOpenConns(1)

				schemaName := fmt.Sprintf("long_join_%d", time.Now().UnixNano())
				if _, err := db.Exec(`CREATE SCHEMA ` + schemaName); err != nil {
					t.Fatalf("create test schema: %v", err)
				}
				t.Cleanup(func() {
					_, _ = db.Exec(`SET search_path TO public`)
					_, _ = db.Exec(`DROP SCHEMA ` + schemaName + ` CASCADE`)
				})
				if _, err := db.Exec(`SET search_path TO ` + schemaName); err != nil {
					t.Fatalf("set search_path: %v", err)
				}
			}

			statementbuilder.InitialiseStatementBuilder(backend.driver)
			auth.PrepareAuthQueries()
			oldCache := resource.OlricCache
			resource.OlricCache = noopTestDMap{}
			t.Cleanup(func() {
				resource.OlricCache = oldCache
				statementbuilder.InitialiseStatementBuilder("sqlite3")
				auth.PrepareAuthQueries()
			})

			initCfg := baseCmsConfig()
			initCfg.Tables = append(initCfg.Tables,
				table_info.TableInfo{
					TableName: "project_milestone",
					Columns:   []api2go.ColumnInfo{{Name: "title", ColumnName: "title", ColumnType: "label", DataType: "varchar(100)"}},
				},
				table_info.TableInfo{
					TableName: "team_member",
					Columns:   []api2go.ColumnInfo{{Name: "full_name", ColumnName: "full_name", ColumnType: "label", DataType: "varchar(100)"}},
				},
			)
			initCfg.AddRelations(api2go.NewTableRelation("project_milestone", "has_many", "team_member"))

			if err := CompileAndValidateSchema(&initCfg); err != nil {
				t.Fatalf("initial CompileAndValidateSchema failed: %v", err)
			}
			if err := InitialiseServerResources(&initCfg, db); err != nil {
				t.Fatalf("initial InitialiseServerResources failed: %v", err)
			}

			rows, err := db.Queryx("SELECT * FROM " + joinTableName + " LIMIT 1")
			if err != nil {
				t.Fatalf("query %d-byte join table %s failed: %v", len(joinTableName), joinTableName, err)
			}
			_ = rows.Close()

			router := gin.New()
			api := api2go.NewAPIWithRouting("api", api2go.NewStaticResolver("/"), gingonic.New(router))
			cruds := map[string]*resource.DbResource{}
			if err := AddResourcesToApi2Go(api, initCfg.Tables, db, &resource.MiddlewareSet{}, nil, nil, cruds); err != nil {
				t.Fatalf("initial AddResourcesToApi2Go failed: %v", err)
			}

			// Simulate restart/upgrade where the long join-table relation is loaded
			// from the persisted world table rather than declared in config files.
			existingTables, err := GetTablesFromWorld(db)
			if err != nil {
				t.Fatalf("GetTablesFromWorld failed: %v", err)
			}
			restartCfg := baseCmsConfig()
			restartCfg.Tables = MergeTables(existingTables, restartCfg.Tables)

			if err := CompileAndValidateSchema(&restartCfg); err != nil {
				t.Fatalf("restart CompileAndValidateSchema failed on persisted long join relation: %v", err)
			}
			if err := InitialiseServerResources(&restartCfg, db); err != nil {
				t.Fatalf("restart InitialiseServerResources failed: %v", err)
			}
			restartRouter := gin.New()
			restartAPI := api2go.NewAPIWithRouting("api", api2go.NewStaticResolver("/"), gingonic.New(restartRouter))
			restartCruds := map[string]*resource.DbResource{}
			if err := AddResourcesToApi2Go(restartAPI, restartCfg.Tables, db, &resource.MiddlewareSet{}, nil, nil, restartCruds); err != nil {
				t.Fatalf("restart AddResourcesToApi2Go failed: %v", err)
			}
		})
	}
}
