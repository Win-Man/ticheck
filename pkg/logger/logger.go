package logger

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Win-Man/ticheck/config"
	"github.com/sirupsen/logrus"
)

var (
	defaultLogLevel      = logrus.InfoLevel
	defaultLogPath       = "ticheck.log"
	defaultLogTimeFormat = "2006/01/02 15:04:05.000"
)

// GetLevel maps a level name to a logrus level. An empty or unknown name falls
// back to info: the fallback used to be debug, which is how a single dr-check run
// could dump whole PD payloads into the log file (one field report had a 367 MB
// ticheck.log). Pass -L debug to get the payload dumps back.
func GetLevel(level string) (a logrus.Level) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return logrus.DebugLevel
	case "warn", "warning":
		return logrus.WarnLevel
	case "error":
		return logrus.ErrorLevel
	case "fatal":
		return logrus.FatalLevel
	}
	return defaultLogLevel
}

// InitLogger Func
func InitLogger(level string, logPath string, Log config.Log) {
	if level == "" && Log.Level == "" {
		level = "info"
	} else if level == "" {
		level = Log.Level
	}

	if logPath == "" && Log.LogPath == "" {
		logPath = defaultLogPath
	} else if logPath == "" {
		logPath = Log.LogPath
	}

	file, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		logrus.Fatalln("Failed to open error log file:", err)
	}
	logrus.SetLevel(GetLevel(level))
	logrus.AddHook(&contextHook{})
	logrus.SetFormatter(&contextFormatter{})
	logrus.SetOutput(file)
}

type contextHook struct{}

func (hook *contextHook) Fire(entry *logrus.Entry) error {
	pc := make([]uintptr, 4)
	cnt := runtime.Callers(6, pc)

	for i := 0; i < cnt; i++ {
		fu := runtime.FuncForPC(pc[i] - 1)
		name := fu.Name()
		if !isSkippedPackageName(name) {
			file, line := fu.FileLine(pc[i] - 1)
			entry.Data["file"] = filepath.Base(file)
			entry.Data["line"] = line
			break
		}
	}
	return nil
}

func (hook *contextHook) Levels() []logrus.Level {
	return logrus.AllLevels
}

// isSKippedPackageName tests wether path name is on log library calling stack.
func isSkippedPackageName(name string) bool {
	return strings.Contains(name, "github.com/sirupsen/logrus") ||
		strings.Contains(name, "github.com/coreos/pkg/capnslog")
}

type contextFormatter struct{}

func (f *contextFormatter) Format(entry *logrus.Entry) ([]byte, error) {
	var b *bytes.Buffer
	if entry.Buffer != nil {
		b = entry.Buffer
	} else {
		b = &bytes.Buffer{}
	}
	fmt.Fprintf(b, "[%s] ", entry.Time.Format(defaultLogTimeFormat))
	fmt.Fprintf(b, "[%s] ", strings.ToUpper(entry.Level.String()))
	if file, ok := entry.Data["file"]; ok {
		fmt.Fprintf(b, "[%s:%v] ", file, entry.Data["line"])
	}
	fmt.Fprintf(b, "[%s]", entry.Message)
	b.WriteByte('\n')

	return b.Bytes(), nil
}
