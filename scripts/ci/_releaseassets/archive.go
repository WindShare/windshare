package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

func copyFile(source, destination string) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		_ = input.Close()
		return err
	}
	_, copyErr := io.Copy(output, input)
	return errors.Join(copyErr, input.Close(), output.Close())
}

func fileModeForArchive(relative string, executables map[string]struct{}) os.FileMode {
	if _, ok := executables[relative]; ok {
		return 0o755
	}
	return 0o644
}

func archiveZip(destination, directory, prefix string, executables map[string]struct{}) error {
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	writer := zip.NewWriter(output)
	walkErr := filepath.WalkDir(directory, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(directory, path)
		if err != nil {
			return err
		}
		slashRelative := filepath.ToSlash(relative)
		header := &zip.FileHeader{Name: prefix + slashRelative, Method: zip.Deflate}
		header.SetMode(fileModeForArchive(slashRelative, executables))
		entryWriter, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(entryWriter, input)
		return errors.Join(copyErr, input.Close())
	})
	return errors.Join(walkErr, writer.Close(), output.Close())
}

func archiveTarGz(destination, directory, prefix string, executables map[string]struct{}) error {
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	gzipWriter, err := gzip.NewWriterLevel(output, gzip.BestCompression)
	if err != nil {
		_ = output.Close()
		return err
	}
	tarWriter := tar.NewWriter(gzipWriter)
	walkErr := filepath.WalkDir(directory, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(directory, path)
		if err != nil {
			return err
		}
		slashRelative := filepath.ToSlash(relative)
		header := &tar.Header{
			Name:     prefix + slashRelative,
			Mode:     int64(fileModeForArchive(slashRelative, executables)),
			Size:     info.Size(),
			ModTime:  time.Unix(0, 0).UTC(),
			Typeflag: tar.TypeReg,
		}
		if err := tarWriter.WriteHeader(header); err != nil {
			return err
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tarWriter, input)
		return errors.Join(copyErr, input.Close())
	})
	return errors.Join(walkErr, tarWriter.Close(), gzipWriter.Close(), output.Close())
}
