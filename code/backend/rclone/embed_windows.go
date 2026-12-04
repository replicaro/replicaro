//go:build windows && amd64

package rclone

import (
	"embed"

	"github.com/local/replicaro/appdata"
)

//go:embed assets/rclone.exe
var embeddedAssets embed.FS

func embeddedExecutable() (appdata.Executable, error) {
	return appdata.ExecutableFromFS(embeddedAssets, "assets/rclone.exe", BinarySHA256), nil
}

func embeddedBinaryName() string { return "rclone.exe" }
func embeddedBinarySHA256() string {
	return "acd80683e23151e93bbe0d6ffa74d26e542ec510332f630beecb9944f8d1a623"
}
