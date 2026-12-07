package dataresource

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/xuri/excelize/v2"
)

type numericImportAdapter struct{ *testSQLAdapter }

func (a *numericImportAdapter) Describe(ctx context.Context, object MetadataNode) (ObjectStructure, error) {
	return ObjectStructure{Columns: []ColumnInfo{{Name: "amount", DataType: "NUMERIC"}}}, nil
}
func TestXLSXImportUsesUnroundedNumericValue(t *testing.T) {
	db, base := openTestSQLite(t)
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE amounts(amount NUMERIC)"); err != nil {
		t.Fatal(err)
	}
	file := excelize.NewFile()
	path := filepath.Join(t.TempDir(), "amounts.xlsx")
	style, err := file.NewStyle(&excelize.Style{NumFmt: 2})
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{file.SetCellValue("Sheet1", "A1", "amount"), file.SetCellValue("Sheet1", "A2", 123.4567), file.SetCellStyle("Sheet1", "A2", "A2", style), file.SaveAs(path)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := file.GetCellValue("Sheet1", "A2", excelize.Options{RawCellValue: true})
	if err != nil || raw != "123.4567" {
		t.Fatalf("raw %q error %v", raw, err)
	}
	file.Close()
	session := &ImportSession{Format: "xlsx", FilePath: path}
	preview, err := (&Service{}).parseXLSXPreview(session)
	if err != nil {
		t.Fatal(err)
	}
	result, err := executeImport(t.Context(), &numericImportAdapter{base}, session, "amounts", "", []string{"amount"}, excelize.Options{})
	if err != nil || result.Error != "" || result.ImportedRows != 1 {
		t.Fatalf("%+v %v", result, err)
	}
	var stored string
	if err = db.QueryRow("SELECT CAST(amount AS TEXT) FROM amounts").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if preview.Preview[1][0] != "123.46" || preview.RawPreview[1][0] != raw || stored != raw {
		t.Fatalf("formatted=%s raw=%s stored=%s want=%s", preview.Preview[1][0], preview.RawPreview[1][0], stored, raw)
	}
}
