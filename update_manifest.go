package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"

	"crocgui/internal/releaseinfo"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

const (
	updateManifestName = "CrocGUI-manifest.json"
	updateBundleName   = "CrocGUI-manifest.sigstore.json"
	maxUpdateManifest  = 8 << 10
	maxUpdateBundle    = 64 << 10
)

// The public-good Sigstore trust snapshot ships with the application so that
// a receiving peer can verify the build with no internet access.
//
//go:embed internal/releaseinfo/sigstore-trusted-root.json
var updateTrustRoot []byte

var updateVerifier = sync.OnceValues(func() (*verify.Verifier, error) {
	trusted, err := root.NewTrustedRootFromJSON(updateTrustRoot)
	if err != nil {
		return nil, err
	}
	return verify.NewVerifier(trusted, verify.WithSignedCertificateTimestamps(1),
		verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
})

type signedUpdate struct {
	Manifest []byte `json:"manifest"`
	Bundle   []byte `json:"bundle"`
}

type releaseManifest struct {
	Version  string                   `json:"version"`
	Archives map[string]updateArchive `json:"archives"`
}

type updateArchive struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func verifyUpdateManifest(signed signedUpdate) (releaseManifest, error) {
	var manifest releaseManifest
	if len(signed.Manifest) == 0 || len(signed.Manifest) > maxUpdateManifest ||
		len(signed.Bundle) == 0 || len(signed.Bundle) > maxUpdateBundle ||
		json.Unmarshal(signed.Manifest, &manifest) != nil {
		return manifest, errors.New("invalid release manifest")
	}
	if _, stable := stableVersion(manifest.Version); !stable {
		return manifest, errors.New("the release manifest has no stable version")
	}
	var attestation bundle.Bundle
	if err := attestation.UnmarshalJSON(signed.Bundle); err != nil {
		return manifest, errors.New("invalid release attestation")
	}
	verifier, err := updateVerifier()
	if err != nil {
		return manifest, errors.New("the release verification trust root could not be loaded")
	}
	identity, err := verify.NewShortCertificateIdentity("https://token.actions.githubusercontent.com", "",
		"https://github.com/"+releaseinfo.Repository+"/.github/workflows/go.yml@refs/tags/"+manifest.Version, "")
	if err != nil {
		return manifest, err
	}
	sum := sha256.Sum256(signed.Manifest)
	result, err := verifier.Verify(&attestation,
		verify.NewPolicy(verify.WithArtifactDigest("sha256", sum[:]), verify.WithCertificateIdentity(identity)))
	if err != nil || result.Statement == nil || result.Statement.GetPredicateType() != "https://slsa.dev/provenance/v1" {
		return manifest, errors.New("the release manifest could not be verified against the Croc GUI release workflow")
	}
	return manifest, nil
}

func validUpdatePlatform(platform string) bool {
	platform, found := strings.CutPrefix(platform, "CrocGUI-")
	system, arch, ok := strings.Cut(platform, "-")
	return found && ok && (system == "windows" || system == "linux" || system == "darwin") &&
		(arch == "amd64" || arch == "arm64")
}

func (m releaseManifest) archive(platform string) (updateArchive, error) {
	archive := m.Archives[platform+".zip"]
	if !validUpdatePlatform(platform) || archive.Size <= 0 || archive.Size > maxUpdateArchive || !validHex(archive.SHA256, 64) {
		return updateArchive{}, errors.New("the verified release has no package for this device")
	}
	return archive, nil
}

func (a updateArchive) verifyFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != a.Size {
		return errors.New("the update package size does not match the verified release")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(file, a.Size+1))
	if err != nil || n != a.Size || hex.EncodeToString(hash.Sum(nil)) != a.SHA256 {
		return errors.New("the update package SHA-256 does not match the verified release")
	}
	return nil
}
