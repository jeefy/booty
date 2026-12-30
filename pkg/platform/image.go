package platform

import (
	"os"
	"regexp"
	"strings"

	"github.com/jeefy/booty/pkg/config"
)

// BootyImageRepo is where the release workflow pushes Booty's image, with
// one tag per release tag (v1.1.0, v1.2.0-rc.1).
const BootyImageRepo = "ghcr.io/jeefy/booty"

// Sources of BootstrapState.BootyImage.
const (
	// BootyImageGiven is an image passed to `platform bootstrap`
	// (--booty-image). It stays until another is passed.
	BootyImageGiven = "given"
	// BootyImageDefault is DefaultBootyImage. Every bootstrap and config
	// sync derives it again, so it follows $BOOTY_IMAGE and Booty upgrades.
	BootyImageDefault = "default"
)

// buildVersion is the version main was built as (-X main.version).
var buildVersion string

// SetBuildVersion records the version main was built as.
func SetBuildVersion(v string) { buildVersion = v }

// releaseTagRe matches a release tag, prereleases included: v1.1.0,
// v1.2.0-rc.1. A `git describe` version past a tag (v1.1.0-3-gabc1234) has
// a second hyphen, so it does not match.
var releaseTagRe = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?$`)

// DefaultBootyImage is the image Booty renders when none was given:
// $BOOTY_IMAGE, else this release's image, else
// DefaultBootyContainerImage. A build whose version is not a release tag
// (a branch build such as main, a build past a tag, a dirty build) renders
// DefaultBootyContainerImage, the last stable release, even where an image
// of its own exists, such as :main, which floats too.
func DefaultBootyImage() string {
	if img := strings.TrimSpace(os.Getenv(config.BootyImageEnv)); img != "" {
		return img
	}
	if releaseTagRe.MatchString(buildVersion) && !strings.HasSuffix(buildVersion, "-dirty") {
		return BootyImageRepo + ":" + buildVersion
	}
	return DefaultBootyContainerImage
}

// resolveBootyImage returns the image a bootstrap or config sync renders,
// and its source: given, else rec's image when it was given (a record
// without a source predates them, and only given images were recorded),
// else DefaultBootyImage.
func resolveBootyImage(given string, rec BootstrapState) (image, source string) {
	switch {
	case given != "":
		return given, BootyImageGiven
	case rec.BootyImage != "" && rec.BootyImageSource != BootyImageDefault:
		return rec.BootyImage, BootyImageGiven
	default:
		return DefaultBootyImage(), BootyImageDefault
	}
}
