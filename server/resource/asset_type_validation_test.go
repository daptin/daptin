package resource

import "testing"

func TestAssetTypeRejectsSVGImageAcrossResourceValues(t *testing.T) {
	for _, name := range []string{"logo.svg", "logo.SVG", "logo.svgz"} {
		file := map[string]interface{}{"name": name, "type": "image/svg+xml", "file": "data:image/svg+xml;base64,PHN2Zy8+"}
		if err := ValidateAssetType("image", name, "image/svg+xml", ""); err == nil {
			t.Errorf("accepted image %s", name)
		}
		if err := validateAssetColumnValue("image", []map[string]interface{}{file}); err == nil {
			t.Errorf("accepted resource image %s", name)
		}
		for _, column := range []string{"file", "file.*", "file.svg|svgz"} {
			if err := validateAssetColumnValue(column, []map[string]interface{}{file}); err != nil {
				t.Errorf("%s %s: %v", column, name, err)
			}
		}
	}
	if err := ValidateAssetType("image", "photo.png", "image/png", ""); err != nil {
		t.Fatal(err)
	}
}
