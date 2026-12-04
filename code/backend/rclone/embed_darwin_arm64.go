//go:build darwin && arm64

package rclone

import "embed"

const embeddedTarget = "darwin_arm64"

//go:embed assets/darwin_arm64/rclone
var targetAssets embed.FS

func init() { embeddedUnixAssets = targetAssets }
func embeddedBinarySHA256() string {
	return "da7c43d491e41966f4af7f5f4ac34f7dac2c8866e3675393ef0316ebc57ccd42"
}
