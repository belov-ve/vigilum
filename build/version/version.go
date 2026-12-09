// Package version предоставляет общую версию всем компонентам Vigilum.
package version

import (
	_ "embed"
	"strings"
)

// Файл одновременно служит источником версии для Go и Docker Compose.
//
//go:embed version.env
var versionFile string

// Version возвращает номер версии без префикса имени переменной.
func Version() string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(versionFile), "VIGILUM_VERSION="))
}
