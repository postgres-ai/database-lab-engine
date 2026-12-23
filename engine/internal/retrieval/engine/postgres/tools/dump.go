/*
2020 © Postgres.ai
*/

package tools

import (
	"bufio"
	"io"
	"strings"
	"time"

	"github.com/pkg/errors"
)

const (
	// DataStateAtFormat describes format of dataStateAt.
	DataStateAtFormat = "20060102150405"

	archiveHeaderLines  = 10
	archiveCreatedLabel = "Archive created at "
	archiveTimeFormat   = "2006-01-02 15:04:05 MST"
)

// DiscoverDataStateAt reads the archive creation time from the pg_restore list header.
func DiscoverDataStateAt(input io.Reader) (string, error) {
	scanner := bufio.NewScanner(input)

	for i := 0; i < archiveHeaderLines && scanner.Scan(); i++ {
		text := scanner.Text()

		start := strings.Index(text, ";")
		if start < 0 {
			continue
		}

		dataStateAt, err := parseDataStateAt(strings.TrimLeft(text[start:], "; "))
		if err != nil {
			return "", errors.Wrap(err, "failed to parse dataStateAt")
		}

		if dataStateAt == "" {
			continue
		}

		return dataStateAt, nil
	}

	if err := scanner.Err(); err != nil {
		return "", errors.Wrap(err, "failed to read archive header")
	}

	return "", errors.New("dataStateAt not found")
}

// parseDataStateAt retrieves date and time from incoming string and returns a formatted string.
func parseDataStateAt(inputLine string) (string, error) {
	if !strings.HasPrefix(inputLine, archiveCreatedLabel) {
		return "", nil
	}

	datetimeString := strings.TrimPrefix(inputLine, archiveCreatedLabel)

	datetime, err := time.Parse(archiveTimeFormat, datetimeString)
	if err != nil {
		return "", err
	}

	return datetime.Format(DataStateAtFormat), nil
}
