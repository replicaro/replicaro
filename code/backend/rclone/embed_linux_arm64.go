//go:build linux && arm64

package rclone

import "embed"

const embeddedTarget = "linux_arm64"

//go:embed assets/linux_arm64/rclone
var targetAssets embed.FS

func init() { embeddedUnixAssets = targetAssets }
func embeddedBinarySHA256() string {
	return "ee07f4d157b53d7b3e4f428aa292b30c1958525eb43afa49291b9b6e988a0ea3"
}
