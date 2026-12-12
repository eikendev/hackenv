// Package download fetches large files through BitTorrent.
package download

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/cenkalti/rain/v2/torrent"
	progressbar "github.com/schollz/progressbar/v3"
)

const (
	progressInterval = 500 * time.Millisecond
	torrentID        = "image"
	databaseName     = ".session.db"
)

// Torrent downloads the single file described by the metainfo into dir and returns its path.
// The client only leeches: it never uploads, and it stops as soon as the file is complete.
// Progress is persisted in dir, so a repeated call with the same dir resumes the download.
func Torrent(ctx context.Context, metaInfo []byte, dir string, verbose bool) (string, error) {
	if !verbose {
		torrent.DisableLogging()
	}

	session, err := torrent.NewSession(sessionConfig(dir))
	if err != nil {
		return "", fmt.Errorf("cannot start torrent session: %w", err)
	}
	defer func() { _ = session.Close() }()

	t, err := addTorrent(session, metaInfo)
	if err != nil {
		return "", err
	}

	path, err := singleFilePath(t, dir)
	if err != nil {
		return "", err
	}

	if err := waitForCompletion(ctx, t); err != nil {
		return "", err
	}

	return path, nil
}

func sessionConfig(dir string) torrent.Config {
	cfg := torrent.DefaultConfig
	cfg.Database = filepath.Join(dir, databaseName)
	cfg.DataDir = dir
	cfg.DataDirIncludesTorrentID = false
	cfg.ResumeOnStartup = false
	cfg.RPCEnabled = false
	cfg.DHTEnabled = false
	cfg.UnchokedPeers = 0
	cfg.OptimisticUnchokedPeers = 0
	cfg.AllowedFastSet = 0
	cfg.MaxPeerAccept = 0
	return cfg
}

func addTorrent(session *torrent.Session, metaInfo []byte) (*torrent.Torrent, error) {
	if t := session.GetTorrent(torrentID); t != nil {
		if err := t.Start(); err != nil {
			return nil, fmt.Errorf("cannot resume torrent: %w", err)
		}
		return t, nil
	}

	t, err := session.AddTorrent(bytes.NewReader(metaInfo), &torrent.AddTorrentOptions{ID: torrentID})
	if err != nil {
		return nil, fmt.Errorf("cannot add torrent: %w", err)
	}
	return t, nil
}

func singleFilePath(t *torrent.Torrent, dir string) (string, error) {
	files, err := t.Files()
	if err != nil {
		return "", fmt.Errorf("cannot list torrent files: %w", err)
	}

	if len(files) != 1 {
		return "", fmt.Errorf("torrent contains %d files, expected exactly one", len(files))
	}

	return filepath.Join(dir, files[0].Path()), nil
}

func waitForCompletion(ctx context.Context, t *torrent.Torrent) error {
	bar := progressbar.DefaultBytes(t.Stats().Bytes.Total, "downloading")
	ticker := time.NewTicker(progressInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.NotifyComplete():
			_ = bar.Finish()
			return nil
		case err := <-t.NotifyStop():
			return fmt.Errorf("torrent stopped before completion: %w", err)
		case <-ticker.C:
			_ = bar.Set64(t.Stats().Bytes.Completed)
		}
	}
}
