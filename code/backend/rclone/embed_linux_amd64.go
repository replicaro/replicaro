//go:build linux && amd64

package rclone

import "embed"

const embeddedTarget = "linux_amd64"

//go:embed assets/linux_amd64/rclone
var targetAssets embed.FS

func init() { embeddedUnixAssets = targetAssets }
func embeddedBinarySHA256() string {
	return "62e4d3e5432f2c685f1834b8bb342058ff0611c99d048aeb44bb8d8fd611527e"
}
