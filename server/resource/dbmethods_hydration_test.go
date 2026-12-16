package resource

import (
	"testing"

	"github.com/artpar/api2go/v2"
	daptinid "github.com/daptin/daptin/server/id"
	"github.com/daptin/daptin/server/table_info"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

func TestHydrationReusesRelatedRowWithIndependentIncludeSlots(t *testing.T) {
	db, err := sqlx.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("CREATE TABLE category (id INTEGER PRIMARY KEY, reference_id BLOB, title TEXT)"); err != nil {
		t.Fatal(err)
	}
	ref := daptinid.DaptinReferenceId(uuid.New())
	if _, err := tx.Exec("INSERT INTO category (id, reference_id, title) VALUES (1, ?, 'Shared')", ref[:]); err != nil {
		t.Fatal(err)
	}

	columns := []api2go.ColumnInfo{
		{Name: "reference_id", ColumnName: "reference_id"},
		{Name: "title", ColumnName: "title"},
	}
	category := &DbResource{model: api2go.NewApi2GoModel("category", columns, 0, nil)}
	documents := &DbResource{
		model:     api2go.NewApi2GoModel("document", nil, 0, nil),
		tableInfo: &table_info.TableInfo{TableName: "document"},
		Cruds:     map[string]*DbResource{"category": category},
	}
	foreignKey := api2go.ForeignKeyData{Namespace: "category", DataSource: "self", KeyName: "id"}
	columnMap := map[string]api2go.ColumnInfo{
		"primary_category_id":   {ColumnName: "primary_category_id", IsForeignKey: true, ForeignKeyData: foreignKey},
		"secondary_category_id": {ColumnName: "secondary_category_id", IsForeignKey: true, ForeignKeyData: foreignKey},
	}
	rows := []map[string]interface{}{
		{"primary_category_id": int64(1), "secondary_category_id": int64(1)},
		{"primary_category_id": int64(1), "secondary_category_id": int64(1)},
	}
	hydrated, includes, err := documents.ResultToArrayOfMapWithTransaction(rows, columnMap,
		map[string]bool{"primary_category_id": true}, tx)
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range hydrated {
		if row["primary_category_id"] != ref || row["secondary_category_id"] != ref {
			t.Fatalf("row %d has incorrect reference linkage: %v", i, row)
		}
		if len(includes[i]) != 1 || includes[i][0]["reference_id"] != ref {
			t.Fatalf("row %d has incorrect selective includes: %v", i, includes[i])
		}
	}
	delete(includes[0][0], "title")
	if includes[1][0]["title"] != "Shared" {
		t.Fatalf("editing one include affected another: %v", includes[1][0])
	}
}
