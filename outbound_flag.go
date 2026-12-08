package main

import (
	"fmt"
	"os"
	"strings"
)

// readPEMFiles reads the comma-separated PEM files of --outbound-ca (a
// filtered network's root certificates) into one bundle.
func readPEMFiles(list string) ([]byte, error) {
	if strings.TrimSpace(list) == "" {
		return nil, nil
	}
	var out []byte
	for _, path := range strings.Split(list, ",") {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if len(data) == 0 {
			return nil, fmt.Errorf("%s: empty file", path)
		}
		out = append(out, data...)
		out = append(out, '\n')
	}
	return out, nil
}
