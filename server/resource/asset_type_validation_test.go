package resource

import (
	"mime"
	"os"
	"os/exec"
	"testing"
)

func TestAssetTypeIgnoresHostMIMEDatabase(t *testing.T) {
	// Isolate changes to Go's process-global MIME registry from other tests.
	if os.Getenv("DAPTIN_TEST_HOST_MIME") != "1" {
		command := exec.Command(os.Args[0], "-test.run=^TestAssetTypeIgnoresHostMIMEDatabase$", "-test.v")
		command.Env = append(os.Environ(), "DAPTIN_TEST_HOST_MIME=1")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("host MIME isolation: %v\n%s", err, output)
		}
		return
	}
	for ext, mediaType := range map[string]string{
		".png": "text/plain", ".svgz": "image/svg+xml-compressed",
		".mp4": "application/octet-stream", ".pdf": "text/plain",
		".daptin-custom": "image/png",
	} {
		if err := mime.AddExtensionType(ext, mediaType); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		column, name, mediaType, content string
		bad                              bool
	}{
		{"image", "photo.PNG", "IMAGE/PNG", "", false},
		{"image", "photo.png", "text/plain", "", true},
		{"image", "logo.svgz", "image/svg+xml", "", true},
		{"image", "photo.daptin-custom", "image/png", "", true},
		{"video", "movie.mp4", "video/mp4", "", false},
		{"video", "movie.mp4", "application/octet-stream", "", true},
		{"file.svg|svgz", "logo.svgz", "image/svg+xml", "", false},
		{"file.svg|svgz", "logo.svgz", "image/svg+xml-compressed", "", true},
		{"file.pdf", "document.pdf", "application/pdf", "", false},
		{"file.pdf", "document.pdf", "text/plain", "", true},
		{"file.daptin-custom", "data.daptin-custom", "application/x-custom", "", false},
		{"file.pdf", "document.pdf", "application/pdf", "data:text/plain;base64,AA==", true},
		{"file.pdf", "document.pdf", "application/pdf", "data:application/pdf;base64,AA==", false},
	} {
		t.Run(test.column+"/"+test.name+"/"+test.mediaType+"/"+test.content, func(t *testing.T) {
			if err := ValidateAssetType(test.column, test.name, test.mediaType, test.content); (err != nil) != test.bad {
				t.Fatalf("error = %v, want rejection %v", err, test.bad)
			}
		})
	}
}

func TestAssetTypeRejectsSVGImageAcrossResourceValues(t *testing.T) {
	for _, name := range []string{"logo.svg", "logo.SVG", "logo.svgz"} {
		file := map[string]interface{}{"name": name, "type": "image/svg+xml", "file": "data:image/svg+xml;base64,PHN2Zy8+"}
		if err := ValidateAssetType("image", name, "image/svg+xml", ""); err == nil {
			t.Errorf("accepted image %s", name)
		}
		if err := validateAssetColumnValue("image", []map[string]interface{}{file}); err == nil {
			t.Errorf("accepted resource image %s", name)
		}
		if err := validateAssetColumnValue("file.svg|svgz", []map[string]interface{}{file}); err != nil {
			t.Errorf("file.svg|svgz %s: %v", name, err)
		}
		for _, column := range []string{"file", "file.*"} {
			if err := ValidateAssetType(column, name, "image/svg+xml", ""); err != nil {
				t.Errorf("%s %s: %v", column, name, err)
			}
		}
	}
	if err := ValidateAssetType("image", "photo.png", "image/png", ""); err != nil {
		t.Fatal(err)
	}
}
