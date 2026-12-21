package codexdesktop

import "io"

func appendProbeLog(path string, record []byte, maxBytes int64) error {
	if int64(len(record)) > maxBytes {
		return nil
	}
	file, err := openProbeLog(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() > maxBytes-int64(len(record)) {
		if err := file.Truncate(0); err != nil {
			return err
		}
	}
	if _, err := file.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	_, err = file.Write(record)
	return err
}
