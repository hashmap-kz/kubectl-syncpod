package pipe

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/hashmap-kz/kubectl-syncpod/internal/clients"
	"github.com/hashmap-kz/kubectl-syncpod/internal/dto"
	"github.com/pkg/sftp"
)

func Download(ctx context.Context, opts *dto.JobOpts) error {
	slog.Info("waiting while SSHD is ready")
	if err := waitForSSHReady(opts.KeyPair, opts.Host, opts.Port, sshWaitTimeout); err != nil {
		return err
	}

	slog.Info("init SSH client")
	client, err := newSFTPClient(opts.KeyPair, opts.Host, opts.Port)
	if err != nil {
		return err
	}
	defer func(client *clients.SFTPClient) {
		err := client.Close()
		if err != nil {
			slog.Error("error closing SFTP client", slog.Any("err", err))
		} else {
			slog.Info("SFTP connection closed")
		}
	}(client)

	remotePath := filepath.ToSlash(filepath.Join(opts.MountPath, filepath.Clean(opts.Remote)))
	local := filepath.ToSlash(filepath.Clean(opts.Local))

	// ensure destination dir
	if err := os.MkdirAll(filepath.ToSlash(local), 0o750); err != nil {
		return err
	}

	slog.Info("begin to download files",
		slog.String("remote", remotePath),
		slog.String("local", local),
	)
	err = downloadFiles(ctx, client.SFTPClient(), remotePath, local, opts.Workers)
	if err != nil {
		slog.Error("error while downloading files", slog.Any("err", err))
	} else {
		slog.Info("download job completed successfully")
	}
	return err
}

func resolveDownloadEntry(client *sftp.Client, walkPath string, info os.FileInfo) (isDir, skip bool) {
	if info.Mode()&os.ModeSymlink != 0 {
		targetInfo, statErr := client.Stat(walkPath)
		if statErr != nil {
			slog.Warn("skipping broken symlink",
				slog.String("remote", walkPath),
				slog.Any("err", statErr),
			)
			return false, true
		}
		if targetInfo.IsDir() {
			slog.Warn("skipping symlink to directory",
				slog.String("remote", walkPath),
			)
			return false, true
		}
		if !targetInfo.Mode().IsRegular() {
			slog.Warn("skipping symlink to non-regular file",
				slog.String("remote", walkPath),
				slog.String("mode", targetInfo.Mode().String()),
			)
			return false, true
		}
		return false, false
	}

	if !info.IsDir() && !info.Mode().IsRegular() {
		slog.Warn("skipping non-regular file",
			slog.String("remote", walkPath),
			slog.String("mode", info.Mode().String()),
		)
		return false, true
	}
	return info.IsDir(), false
}

func getFilesToDownload(client *sftp.Client, remotePath, localPath string) ([]dto.WorkerJob, error) {
	var jobs []dto.WorkerJob
	walker := client.Walk(remotePath)
	for walker.Step() {
		if err := walker.Err(); err != nil {
			return nil, err
		}
		walkPath := walker.Path()
		isDir, skip := resolveDownloadEntry(client, walkPath, walker.Stat())
		if skip {
			continue
		}

		relPath, err := filepath.Rel(remotePath, walkPath)
		if err != nil {
			return nil, err
		}
		localFilePath := filepath.Join(localPath, relPath)
		jobs = append(jobs, dto.WorkerJob{
			RemotePath: walkPath,
			LocalPath:  localFilePath,
			IsDir:      isDir,
		})
	}
	return jobs, nil
}

func downloadFiles(ctx context.Context, client *sftp.Client, remotePath, localPath string, workers int) error {
	files, err := getFilesToDownload(client, remotePath, localPath)
	if err != nil {
		return err
	}

	if workers <= 0 {
		workers = 1
	}

	slog.Info("starting concurrent file download",
		slog.Int("workers", workers),
		slog.Int("files", len(files)),
	)

	filesChan := make(chan dto.WorkerJob, len(files))
	errorChan := make(chan error, len(files))
	var wg sync.WaitGroup

	// Start worker goroutines
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for jb := range filesChan {
				if ctx.Err() != nil {
					return
				}
				err := downloadFile(client, jb)
				if err != nil {
					select {
					case errorChan <- err:
					default:
					}
				}
			}
		}()
	}

	// Send found files to worker chan
	for _, path := range files {
		filesChan <- path
	}
	close(filesChan) // Close the task channel once all tasks are submitted

	// Wait for all workers to finish
	go func() {
		wg.Wait()
		close(errorChan)
	}()

	var lastErr error
	for e := range errorChan {
		slog.Error("file download error",
			slog.Any("err", e),
		)
		lastErr = e
	}
	return lastErr
}

func downloadFile(client *sftp.Client, jb dto.WorkerJob) error {
	remotePath := filepath.ToSlash(jb.RemotePath)
	localPath := filepath.ToSlash(jb.LocalPath)

	if jb.IsDir {
		return os.MkdirAll(localPath, 0o750)
	}

	slog.Debug("download file",
		slog.String("remote", remotePath),
		slog.String("local", localPath),
	)

	srcFile, err := client.Open(remotePath)
	if err != nil {
		return fmt.Errorf("open remote: %w", err)
	}
	defer srcFile.Close()

	if err := os.MkdirAll(filepath.ToSlash(filepath.Dir(localPath)), 0o750); err != nil {
		return fmt.Errorf("mkdir for file: %w", err)
	}

	dstFile, err := os.Create(localPath)
	if err != nil {
		return fmt.Errorf("create local: %w", err)
	}
	defer dstFile.Close()

	if _, err := io.Copy(dstFile, srcFile); err != nil {
		return fmt.Errorf("copy file: %w", err)
	}
	return nil
}
