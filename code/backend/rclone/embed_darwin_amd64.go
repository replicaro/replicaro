//go:build darwin && amd64

package rclone

import "embed"

const embeddedTarget = "darwin_amd64"

//go:embed assets/darwin_amd64/rclone
var targetAssets embed.FS

func init() { embeddedUnixAssets = targetAssets }
func embeddedBinarySHA256() string {
	return "bb30e446216e1d9f2a3121ea81e61e0627672087d0445be91e120373cd4968cf"
}
