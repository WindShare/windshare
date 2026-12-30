// Package assetname keeps release packaging and Homebrew URLs on the same naming contract.
package assetname

// Client downloads use the same CPU labels as the desktop installers.
func CLI(version, goos, goarch string) string {
	arch := goarch
	if goarch == "amd64" {
		arch = "x64"
	}
	extension := ".tar.gz"
	if goos == "windows" {
		extension = ".zip"
	}
	return "windshare-cli-" + version + "-" + goos + "-" + arch + extension
}

// Server provisioning scripts derive the suffix from GOARCH or dpkg.
func Relay(version, goos, goarch string) string {
	return "wsrelay-" + version + "-" + goos + "-" + goarch + ".tar.gz"
}
