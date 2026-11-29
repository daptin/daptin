package actions

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/artpar/rclone/cmd"
	"github.com/artpar/rclone/fs"
	"github.com/artpar/rclone/fs/accounting"
	"github.com/artpar/rclone/fs/filter"
	"github.com/daptin/daptin/server/actionresponse"
	"github.com/daptin/daptin/server/resource"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"net/http"
	"time"

	//"os"
	"archive/zip"
	"github.com/artpar/api2go/v2"
	"github.com/artpar/rclone/fs/sync"
	storagefs "github.com/daptin/daptin/server/filesystem"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type fileUploadActionPerformer struct {
	cruds map[string]*resource.DbResource
}

func (actionPerformer *fileUploadActionPerformer) Name() string {
	return "cloudstore.file.upload"
}

func decodeCloudStoreFileContent(value string) ([]byte, error) {
	if len(value) >= 5 && strings.EqualFold(value[:5], "data:") {
		header, encoded, ok := strings.Cut(value[5:], ",")
		if !ok || !strings.HasSuffix(strings.ToLower(header), ";base64") {
			return nil, fmt.Errorf("invalid base64 data URL")
		}
		value = encoded
	}
	return base64.StdEncoding.Strict().DecodeString(value)
}

// These limits apply across all ZIPs in one performer invocation, including
// directory entries and repeated names. Declared sizes only provide an early
// rejection; actual decompressed bytes consume the same shared budget.
const (
	cloudStoreZipMaxBytes   int64 = 1 << 30
	cloudStoreZipMaxEntries       = 10000
)

var errCloudStoreZipLimit = errors.New("archive exceeds extraction limits")

type zipExtractionBudget struct {
	bytes   int64
	entries int
}

func unzip(archive, target string, budget *zipExtractionBudget) error {
	reader, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer reader.Close()
	if len(reader.File) > budget.entries {
		return errCloudStoreZipLimit
	}
	budget.entries -= len(reader.File)
	if err := os.MkdirAll(target, 0755); err != nil {
		return err
	}
	for _, file := range reader.File {
		entryName, err := storagefs.ValidatePath(file.Name)
		if err != nil {
			return err
		}
		if entryName == "" || entryName == "." {
			continue
		}
		safePath, err := storagefs.ResolveLocalPath(target, entryName)
		if err != nil {
			return err
		}
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(safePath, 0755); err != nil {
				return err
			}
			continue
		}
		if err := extractCloudStoreZipEntry(file, safePath, budget); err != nil {
			return err
		}
	}
	return nil
}

// Close both descriptors before the next member. Never write more than the
// remaining budget, even when an archive lies about its uncompressed size.
func extractCloudStoreZipEntry(file *zip.File, destination string, budget *zipExtractionBudget) error {
	if file.UncompressedSize64 > uint64(budget.bytes) {
		return errCloudStoreZipLimit
	}
	source, err := file.Open()
	if err != nil {
		return err
	}
	defer source.Close()
	if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
		return err
	}
	target, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(target, io.LimitReader(source, budget.bytes))
	budget.bytes -= written
	closeErr := target.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	// Reading through EOF also verifies the ZIP checksum at the exact limit.
	var extra [1]byte
	if n, err := io.ReadFull(source, extra[:]); n > 0 {
		return errCloudStoreZipLimit
	} else if err != io.EOF {
		return err
	}
	return nil
}

func (actionPerformer *fileUploadActionPerformer) DoAction(request actionresponse.Outcome, inFields map[string]interface{}, transaction *sqlx.Tx) (api2go.Responder, []actionresponse.ActionResponse, []error) {

	responses := make([]actionresponse.ActionResponse, 0)

	atPath, ok := inFields["path"].(string)
	files, ok := inFields["file"].([]interface{})
	if !ok {
		return nil, nil, []error{api2go.NewHTTPError(nil, "invalid file attachment", http.StatusBadRequest)}
	}
	atPath, err := storagefs.ValidatePath(atPath)
	if err != nil {
		return nil, nil, []error{api2go.NewHTTPError(nil, "invalid file path", http.StatusBadRequest)}
	}
	for _, fileInterface := range files {
		file, ok := fileInterface.(map[string]interface{})
		if !ok {
			return nil, nil, []error{api2go.NewHTTPError(nil, "invalid file attachment", http.StatusBadRequest)}
		}
		fileName, ok := file["name"].(string)
		if !ok {
			return nil, nil, []error{api2go.NewHTTPError(nil, "file name is required", http.StatusBadRequest)}
		}
		fileName, err = storagefs.ValidatePath(fileName)
		if err != nil {
			return nil, nil, []error{api2go.NewHTTPError(nil, "invalid file path", http.StatusBadRequest)}
		}
		if fileName == "" {
			return nil, nil, []error{api2go.NewHTTPError(nil, "file name is required", http.StatusBadRequest)}
		}
		file["name"] = fileName
		filePath := ""
		if file["path"] != nil {
			filePath, ok = file["path"].(string)
			if !ok {
				return nil, nil, []error{api2go.NewHTTPError(nil, "invalid file path", http.StatusBadRequest)}
			}
			filePath, err = storagefs.ValidatePath(filePath)
			if err != nil {
				return nil, nil, []error{api2go.NewHTTPError(nil, "invalid file path", http.StatusBadRequest)}
			}
		}
		file["path"] = filePath
	}

	storageRoot := inFields["root_path"].(string)
	localStorageRoot := ""
	rootPath := storageRoot
	isLocal, err := isLocalCloudStore(inFields)
	if err != nil {
		return nil, nil, []error{err}
	}
	if isLocal {
		localStorageRoot = storageRoot
		rootPath, err = storagefs.ResolveLocalPath(storageRoot, atPath)
	} else {
		rootPath, err = storagefs.ResolvePath(storageRoot, atPath)
	}
	if err != nil {
		return nil, nil, []error{err}
	}
	if localStorageRoot != "" {
		for _, fileInterface := range files {
			file := fileInterface.(map[string]interface{})
			if _, err := storagefs.ResolveLocalPath(localStorageRoot, path.Join(atPath, file["path"].(string), file["name"].(string))); err != nil {
				return nil, nil, []error{api2go.NewHTTPError(nil, "invalid file path", http.StatusBadRequest)}
			}
		}
	}

	u, _ := uuid.NewV7()
	sourceDirectoryName := "upload-" + u.String()[0:8]
	tempDirectoryPath, err := os.MkdirTemp(os.Getenv("DAPTIN_CACHE_FOLDER"), sourceDirectoryName)
	log.Debugf("Temp directory for this upload fileUploadActionPerformer: %v", tempDirectoryPath)
	if err != nil {
		return nil, nil, []error{err}
	}
	queued := false
	defer func() {
		if !queued {
			_ = os.RemoveAll(tempDirectoryPath)
		}
	}()

	budget := zipExtractionBudget{bytes: cloudStoreZipMaxBytes, entries: cloudStoreZipMaxEntries}
	for _, fileInterface := range files {
		file := fileInterface.(map[string]interface{})
		fileName := file["name"].(string)
		filePath := file["path"].(string)
		temproryFilePath, err := storagefs.ResolveLocalPath(tempDirectoryPath, path.Join(filePath, fileName))
		if err != nil {
			return nil, nil, []error{err}
		}

		fileContentsBase64, ok := file["file"].(string)
		if !ok {
			fileContentsBase64, ok = file["contents"].(string)
			if !ok {
				continue
			}
		}
		fileBytes, err := decodeCloudStoreFileContent(fileContentsBase64)
		if err != nil {
			return nil, nil, []error{api2go.NewHTTPError(nil, "invalid file content", http.StatusBadRequest)}
		}
		log.Infof("[116] Write file [%v] for upload", temproryFilePath)

		fileDir := filepath.Dir(temproryFilePath)
		if err := os.MkdirAll(fileDir, 0755); err != nil {
			return nil, nil, []error{err}
		}

		err = os.WriteFile(temproryFilePath, fileBytes, 0666)
		if err != nil {
			return nil, nil, []error{err}
		}
		file["md5"] = resource.GetMD5Hash(fileBytes)
		file["size"] = len(fileBytes)

		if EndsWithCheck(fileName, ".zip") {
			err = unzip(temproryFilePath, filepath.Dir(temproryFilePath), &budget)
			resource.CheckErr(err, "Failed to unzip file")
			if errors.Is(err, errCloudStoreZipLimit) {
				return nil, nil, []error{api2go.NewHTTPError(err, err.Error(), http.StatusRequestEntityTooLarge)}
			}
			if err != nil {
				return nil, nil, []error{err}
			}

		}

	}
	if localStorageRoot != "" {
		if err := storagefs.ValidateLocalTreeDestination(localStorageRoot, atPath, tempDirectoryPath); err != nil {
			return nil, nil, []error{api2go.NewHTTPError(nil, "invalid file path", http.StatusBadRequest)}
		}
	}
	args := []string{
		tempDirectoryPath,
		rootPath,
	}
	log.Infof("[183] Upload source [%v] target [%v] with [%v]", tempDirectoryPath, rootPath, inFields["credential_name"])

	credentialName, _ := inFields["credential_name"].(string)
	if err := resource.ConfigureCloudStoreCredential(actionPerformer.cruds["credential"], credentialName, rootPath, !isLocal, transaction); err != nil {
		_ = os.RemoveAll(tempDirectoryPath)
		return nil, nil, []error{err}
	}

	fsrc, fdst := cmd.NewFsSrcDst(args)
	cobraCommand := &cobra.Command{
		Use: fmt.Sprintf("File upload action from [%v]", tempDirectoryPath),
	}
	ctx := context.Background()
	ctx = accounting.WithStatsGroup(ctx, "transfer-"+fmt.Sprintf("%d", time.Now().Unix()))
	newFilter, _ := filter.NewFilter(nil)
	ctx = filter.ReplaceConfig(ctx, newFilter)
	defaultConfig := fs.ConfigInfo{}

	defaultConfig.LogLevel = fs.LogLevelDebug

	queued = true
	go func() {
		// The transfer owns staging until all rclone attempts have finished.
		defer func() {
			resource.InfoErr(os.RemoveAll(tempDirectoryPath), "Failed to remove temp directory after upload")
		}()
		cmd.Run(true, false, cobraCommand, func() error {
			if fsrc == nil || fdst == nil {
				return fmt.Errorf("upload source or destination is unavailable")
			}
			defaultConfig.DeleteMode = fs.DeleteModeOff
			defaultConfig.ErrorOnNoTransfer = true
			err := sync.CopyDir(ctx, fdst, fsrc, false)
			resource.InfoErr(err, "[187] Failed to sync files for upload to cloud")
			return err
		})
	}()

	restartAttrs := make(map[string]interface{})
	restartAttrs["type"] = "success"
	restartAttrs["message"] = "Cloud storage file upload queued"
	restartAttrs["title"] = "Success"
	actionResponse := resource.NewActionResponse("client.notify", restartAttrs)
	responses = append(responses, actionResponse)

	return nil, responses, nil
}

func NewFileUploadActionPerformer(cruds map[string]*resource.DbResource) (actionresponse.ActionPerformerInterface, error) {

	handler := fileUploadActionPerformer{
		cruds: cruds,
	}

	return &handler, nil

}
