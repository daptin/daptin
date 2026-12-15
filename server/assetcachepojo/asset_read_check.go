package assetcachepojo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"

	"github.com/artpar/rclone/fs"
	"github.com/artpar/rclone/fs/config/configmap"
	"github.com/artpar/rclone/fs/fspath"
)

type CloudStoreReadStatus string

const (
	CloudStoreListable             CloudStoreReadStatus = "listable"
	CloudStoreRootMissing          CloudStoreReadStatus = "root_missing"
	CloudStoreAccessDenied         CloudStoreReadStatus = "access_denied"
	CloudStoreProviderUnavailable  CloudStoreReadStatus = "provider_unavailable"
	CloudStoreConfigurationInvalid CloudStoreReadStatus = "configuration_invalid"
)

// CheckStoredRoot checks directory listing at the saved storage root.
func (afc *AssetFolderCache) CheckStoredRoot(ctx context.Context) CloudStoreReadStatus {
	if ctx.Err() != nil {
		return CloudStoreProviderUnavailable
	}
	root, _, err := afc.storedPath("")
	if err != nil {
		return cloudStoreReadStatus(err, CloudStoreConfigurationInvalid)
	}
	if afc.CloudStore.StoreType == "local" {
		return cloudStoreReadStatus(readFirstLocalEntry(root), CloudStoreProviderUnavailable)
	}

	store, err := afc.openReadCheckFilesystem(ctx, root)
	if err != nil {
		return cloudStoreReadStatus(err, CloudStoreConfigurationInvalid)
	}
	if list := store.Features().ListP; list != nil {
		enough := errors.New("received a directory listing")
		err = list(ctx, "", func(entries fs.DirEntries) error {
			if len(entries) > 0 {
				return enough
			}
			return nil
		})
		if errors.Is(err, enough) {
			err = nil
		}
	} else {
		_, err = store.List(ctx, "")
	}
	return cloudStoreReadStatus(err, CloudStoreProviderUnavailable)
}

func readFirstLocalEntry(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fs.ErrorDirNotFound
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	_, err = dir.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func (afc *AssetFolderCache) openReadCheckFilesystem(ctx context.Context, root string) (fs.Fs, error) {
	parsed, err := fspath.Parse(root)
	if err != nil || parsed.Name == "" || strings.Trim(parsed.Path, "/") == "" {
		return nil, errors.New("remote cloud store requires a configured directory")
	}
	options := make(configmap.Simple)
	for key, value := range afc.cloudFilesystemOptions() {
		options[key] = fmt.Sprint(value)
	}
	for key, value := range parsed.Config {
		options[key] = value
	}
	backend, err := fs.Find(options["type"])
	if err != nil {
		return nil, err
	}
	// Use the saved options directly so the probe neither overwrites nor reads
	// another store's process-wide settings for the same remote alias.
	config := fs.ConfigMap(backend.Prefix, backend.Options, "", options).ClearSetters()
	directory := parsed.Path
	if backend.Name == "s3" {
		// A trailing slash avoids a HEAD of a same-named object before listing.
		directory = strings.TrimRight(directory, "/") + "/"
	}
	return backend.NewFs(ctx, parsed.Name, directory, config)
}

func cloudStoreReadStatus(err error, fallback CloudStoreReadStatus) CloudStoreReadStatus {
	switch {
	case err == nil:
		return CloudStoreListable
	case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOTDIR),
		errors.Is(err, fs.ErrorDirNotFound), errors.Is(err, fs.ErrorIsFile):
		return CloudStoreRootMissing
	case errors.Is(err, os.ErrPermission):
		return CloudStoreAccessDenied
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return CloudStoreProviderUnavailable
	}
	var providerError interface{ HTTPStatusCode() int }
	if errors.As(err, &providerError) {
		switch providerError.HTTPStatusCode() {
		case http.StatusUnauthorized, http.StatusForbidden:
			return CloudStoreAccessDenied
		case http.StatusNotFound:
			return CloudStoreRootMissing
		default:
			return CloudStoreProviderUnavailable
		}
	}
	var networkError net.Error
	if errors.As(err, &networkError) {
		return CloudStoreProviderUnavailable
	}
	return fallback
}
