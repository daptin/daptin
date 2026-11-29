package resource

import (
	"fmt"
	"mime"
	"path"
	"strings"
)

// Asset validation is backend policy. Do not use mime.TypeByExtension here:
// it lets host MIME files and the Windows registry change access to uploads.
var assetMediaTypes = map[string]string{
	".avif": "image/avif",
	".bmp":  "image/bmp",
	".gif":  "image/gif",
	".ico":  "image/vnd.microsoft.icon",
	".jpeg": "image/jpeg",
	".jpg":  "image/jpeg",
	".png":  "image/png",
	".svg":  "image/svg+xml",
	".svgz": "image/svg+xml",
	".tif":  "image/tiff",
	".tiff": "image/tiff",
	".webp": "image/webp",
	".avi":  "video/x-msvideo",
	".m4v":  "video/x-m4v",
	".mkv":  "video/x-matroska",
	".mov":  "video/quicktime",
	".mp4":  "video/mp4",
	".mpeg": "video/mpeg",
	".mpg":  "video/mpeg",
	".ogv":  "video/ogg",
	".webm": "video/webm",
	".aac":  "audio/aac",
	".flac": "audio/flac",
	".m4a":  "audio/mp4",
	".mp3":  "audio/mpeg",
	".oga":  "audio/ogg",
	".ogg":  "audio/ogg",
	".wav":  "audio/wav",
	".csv":  "text/csv",
	".css":  "text/css",
	".htm":  "text/html",
	".html": "text/html",
	".js":   "text/javascript",
	".json": "application/json",
	".md":   "text/markdown",
	".mjs":  "text/javascript",
	".txt":  "text/plain",
	".xml":  "application/xml",
	".pdf":  "application/pdf",
	".doc":  "application/msword",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xls":  "application/vnd.ms-excel",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".ppt":  "application/vnd.ms-powerpoint",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".gz":   "application/gzip",
	".tar":  "application/x-tar",
	".zip":  "application/zip",
}

// ValidateAssetType checks the metadata supplied for a restricted asset column.
// It does not inspect file contents.
func ValidateAssetType(columnType, name, declaredType, content string) error {
	columnType = strings.ToLower(columnType)
	if columnType != "image" && columnType != "video" && !strings.HasPrefix(columnType, "file.") {
		return nil
	}
	if columnType == "file.*" {
		return nil
	}

	ext := strings.ToLower(path.Ext(name))
	if ext == "" || declaredType == "" {
		return fmt.Errorf("filename extension and MIME type are required")
	}
	mediaType, _, err := mime.ParseMediaType(declaredType)
	if err != nil {
		return fmt.Errorf("invalid MIME type")
	}
	mediaType = strings.ToLower(mediaType)
	if columnType == "image" && (ext == ".svg" || ext == ".svgz" || mediaType == "image/svg+xml") {
		return fmt.Errorf("SVG is not allowed in image columns")
	}
	expectedType := assetMediaTypes[ext]
	if expectedType == "" && (columnType == "image" || columnType == "video") {
		return fmt.Errorf("unsupported file extension %q", ext)
	}
	if expectedType != "" {
		expectedType, _, err = mime.ParseMediaType(expectedType)
		if err != nil || !strings.EqualFold(mediaType, expectedType) {
			return fmt.Errorf("filename extension and MIME type do not match")
		}
	}

	switch columnType {
	case "image", "video":
		if !strings.HasPrefix(mediaType, columnType+"/") {
			return fmt.Errorf("file type is not %s", columnType)
		}
	default:
		allowed := false
		for _, suffix := range strings.Split(strings.TrimPrefix(columnType, "file."), "|") {
			if ext == "."+suffix {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("file extension %q is not allowed", ext)
		}
	}

	if len(content) >= 5 && strings.EqualFold(content[:5], "data:") {
		header, _, ok := strings.Cut(content[5:], ",")
		if !ok {
			return fmt.Errorf("invalid data URL")
		}
		contentType, _, err := mime.ParseMediaType(strings.Split(header, ";")[0])
		if err != nil || !strings.EqualFold(contentType, mediaType) {
			return fmt.Errorf("data URL MIME type does not match file metadata")
		}
	}
	return nil
}

func validateAssetColumnValue(columnType string, value interface{}) error {
	if columnType != "image" && columnType != "video" && !strings.HasPrefix(columnType, "file.") {
		return nil
	}
	if columnType == "file.*" || value == nil {
		return nil
	}
	switch raw := value.(type) {
	case string:
		if !strings.HasPrefix(strings.TrimSpace(raw), "[") {
			return nil // Inline binary values have no file metadata.
		}
	case []byte:
		if !strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
			return nil
		}
	}
	files, err := assetColumnFiles(value)
	if err != nil {
		return fmt.Errorf("invalid asset value: %w", err)
	}
	for _, file := range files {
		if isInlineFileAsset(file) {
			continue
		}
		name, _ := file["name"].(string)
		mediaType, _ := file["type"].(string)
		content, _ := file["file"].(string)
		if err := ValidateAssetType(columnType, name, mediaType, content); err != nil {
			return err
		}
	}
	return nil
}
