// Package assetname keeps release packaging and Homebrew URLs on the same naming contract.
package assetname

// Platform translates Go build targets only at the distribution boundary.
func Platform(goos, goarch string) string {
	if goarch == "amd64" {
		return goos + "-x64"
	}
	return goos + "-" + goarch
}

func CLI(version, goos, goarch string) string {
	extension := ".tar.gz"
	if goos == "windows" {
		extension = ".zip"
	}
	return "windshare-cli-" + version + "-" + Platform(goos, goarch) + extension
}

func Relay(version, goos, goarch string) string {
	return "wsrelay-" + version + "-" + Platform(goos, goarch) + ".tar.gz"
}
