package logging

import (
	"log"
	"strings"
	"sync"
)

var settingsProvider struct {
	sync.RWMutex
	read func() []string
}

// SetLevelsProvider 绑定系统设置读取入口，使日志级别变更无需重启即可生效。
func SetLevelsProvider(read func() []string) {
	settingsProvider.Lock()
	settingsProvider.read = read
	settingsProvider.Unlock()
}

func enabled(level string) bool {
	settingsProvider.RLock()
	read := settingsProvider.read
	settingsProvider.RUnlock()
	if read == nil {
		return level != "debug"
	}
	levels := read()
	if len(levels) == 0 {
		return level != "debug"
	}
	for _, configured := range levels {
		if strings.EqualFold(strings.TrimSpace(configured), level) {
			return true
		}
	}
	return false
}

func Infof(format string, values ...any) {
	if enabled("info") {
		log.Printf(format, values...)
	}
}

func Warningf(format string, values ...any) {
	if enabled("warning") {
		log.Printf(format, values...)
	}
}

func Errorf(format string, values ...any) {
	if enabled("error") {
		log.Printf(format, values...)
	}
}
