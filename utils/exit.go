package utils

import (
	"os"

	log "github.com/sirupsen/logrus"
)

func ExitWithError(err error, message string, l *log.Entry) {
	l.WithError(err).Fatal(message)
	os.Exit(1)
}
