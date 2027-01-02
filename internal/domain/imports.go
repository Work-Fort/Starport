// SPDX-License-Identifier: Apache-2.0

package domain

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const (
	manifestOCI    = "application/vnd.oci.image.manifest.v1+json"
	manifestDocker = "application/vnd.docker.distribution.manifest.v2+json"

	// MaxDocument is how large a manifest or config may be. They are read into memory,
	// unlike large layers.
	MaxDocument = 8 << 20
)

var (
	platformRE     = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9_]+(/[a-z0-9.]+)?$`)
	artifactBaseRE = regexp.MustCompile(`^https://[a-z0-9-]+(\.[a-z0-9-]+)*(:[0-9]{1,5})?(/[A-Za-z0-9_~-][A-Za-z0-9._~-]*)*$`)
)

// ArtifactImport asks for one image of a published release in a catalog to be copied to
// Factory. Unlike Catalog, which only says where a release is from, it has something done.
type ArtifactImport struct {
	Catalog     string `json:"catalog"`
	Entry       string `json:"entry"`
	Release     string `json:"release"`
	EntryDigest string `json:"entry_digest"`
	Platform    string `json:"platform"`
	// Image is the manifest for the platform, and where in Factory it goes.
	Image ImageRef `json:"image"`
	// SourceIndex is where the manifest came from. It is never imported.
	SourceIndex string `json:"source_index,omitempty"`
}

// ImportField is what a request calls a member of its nth import.
func ImportField(n int, member string) string {
	return fmt.Sprintf("artifact_imports[%d].%s", n, member)
}

// NamesCatalog reports whether the import names a catalog that could exist. Another one
// is refused as invalid, and nobody needs to be asked about it.
func (a ArtifactImport) NamesCatalog() bool { return opaqueRE.MatchString(a.Catalog) }

// NamesRepository is NamesCatalog for the repository.
func (a ArtifactImport) NamesRepository() bool { return opaqueRE.MatchString(a.Image.Repository) }

func (a ArtifactImport) check(n int) error {
	for _, id := range []struct{ member, value string }{
		{"catalog_id", a.Catalog}, {"entry_id", a.Entry}, {"release_id", a.Release}, {"target_image_repo_id", a.Image.Repository},
	} {
		if !opaqueRE.MatchString(id.value) {
			return invalid(ImportField(n, id.member), "want an ID")
		}
	}
	for _, d := range []struct{ member, value string }{
		{"entry_digest", a.EntryDigest}, {"platform_manifest_digest", a.Image.Digest}, {"source_index_digest", a.SourceIndex},
	} {
		if !digestRE.MatchString(d.value) && (d.member != "source_index_digest" || d.value != "") {
			return invalid(ImportField(n, d.member), "want sha256: and 64 lowercase hex characters")
		}
	}
	if !platformRE.MatchString(a.Platform) {
		return invalid(ImportField(n, "platform"), "want os/architecture or os/architecture/variant")
	}
	if a.SourceIndex == a.Image.Digest {
		return invalid(ImportField(n, "source_index_digest"), "is that of the manifest")
	}
	return nil
}

// TooManyImports refuses more imports than a release can have images.
func TooManyImports(imports []ArtifactImport) error {
	if len(imports) > maxComponents {
		return invalid("artifact_imports", "want at most %d", maxComponents)
	}
	return nil
}

// checkImports checks all imports of a request for the release r.
func checkImports(imports []ArtifactImport, r Release) error {
	if err := TooManyImports(imports); err != nil {
		return err
	}
	for n, a := range imports {
		if err := a.check(n); err != nil {
			return err
		}
		if !slices.ContainsFunc(r.Components, func(c Component) bool { return c.Image == a.Image }) {
			return invalid(fmt.Sprintf("artifact_imports[%d]", n), "no component of the release has this image")
		}
		if slices.ContainsFunc(imports[:n], func(o ArtifactImport) bool { return o.Image == a.Image }) {
			return invalid(fmt.Sprintf("artifact_imports[%d]", n), "another entry has the same image")
		}
		if r.Catalog == nil {
			continue
		}
		for _, same := range []struct{ member, have, want string }{
			{"catalog_id", a.Catalog, r.Catalog.ID}, {"entry_id", a.Entry, r.Catalog.Entry}, {"entry_digest", a.EntryDigest, r.Catalog.Digest},
		} {
			if same.have != same.want {
				return invalid(ImportField(n, same.member), "is another one than in release.catalog_source")
			}
		}
	}
	return nil
}

// CatalogSource is a catalog that the Fort approves.
type CatalogSource struct{ ID, URL string }

// CatalogRelease is what a catalog says about the published release of an app.
type CatalogRelease struct {
	EntryDigest string
	ID          string // empty if the catalog delivers no images of it
	BaseURL     string // where the objects are
	Images      []CatalogImage
	// Paused says that the catalog pauses new installs, because of a serious problem.
	Paused bool
}

// CatalogImage is the image of a release for one platform.
type CatalogImage struct {
	Platform string
	Manifest Descriptor
	Config   Descriptor
}

// Descriptor is an object of an image.
type Descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

// Hex is the digest without its algorithm.
func (d Descriptor) Hex() string { return strings.TrimPrefix(d.Digest, "sha256:") }

// InstallsPaused is the error for an app whose new installs are paused. field has the digest
// of its entry.
func InstallsPaused(field string) error {
	return &FieldError{Field: field, Problem: ProblemInstallsPaused, Kind: ErrInstallsPaused}
}

// Find returns the image that import n asks for. It fails with what doesn't fit.
func (r CatalogRelease) Find(n int, a ArtifactImport) (CatalogImage, error) {
	misfit := func(problem string) error { return invalid(ImportField(n, "platform_manifest_digest"), "%s", problem) }
	switch {
	case r.EntryDigest != a.EntryDigest:
		return CatalogImage{}, invalid(ImportField(n, "entry_digest"), "the catalog has another entry now")
	case r.ID != a.Release:
		return CatalogImage{}, misfit("the catalog doesn't deliver this release")
	case !artifactBaseRE.MatchString(r.BaseURL):
		return CatalogImage{}, misfit("the catalog doesn't say where the images are")
	}
	i := slices.IndexFunc(r.Images, func(c CatalogImage) bool { return c.Manifest.Digest == a.Image.Digest })
	if i < 0 {
		return CatalogImage{}, misfit("the release doesn't have this manifest")
	}
	image := r.Images[i]
	if !fits(a.Platform, image.Platform) {
		return CatalogImage{}, invalid(ImportField(n, "platform"), "the manifest is for another platform")
	}
	if image.Manifest.Size < 1 || image.Manifest.Size > MaxDocument {
		return CatalogImage{}, misfit("the manifest is empty or too large")
	}
	return image, nil
}

// fits reports whether an image for the platform have is one for want, which may leave
// the variant open.
func fits(want, have string) bool {
	return have == want || strings.Count(want, "/") == 1 && strings.HasPrefix(have, want+"/")
}

// ImageManifest lists the objects of one image.
type ImageManifest struct {
	MediaType string
	Config    Descriptor
	Layers    []Descriptor // each once
}

// Blobs are the config and then the layers.
func (m ImageManifest) Blobs() []Descriptor { return append([]Descriptor{m.Config}, m.Layers...) }

// ReadManifest reads the manifest of image for import n. raw has its digest already. An
// index isn't one.
func (c CatalogImage) ReadManifest(n int, raw []byte) (ImageManifest, error) {
	misfit := func(problem string) (ImageManifest, error) {
		return ImageManifest{}, invalid(ImportField(n, "platform_manifest_digest"), "%s", problem)
	}
	var in struct {
		SchemaVersion int             `json:"schemaVersion"`
		MediaType     string          `json:"mediaType"`
		Config        *Descriptor     `json:"config"`
		Layers        []Descriptor    `json:"layers"`
		Manifests     json.RawMessage `json:"manifests"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return misfit("it isn't a manifest")
	}
	if in.MediaType == "" {
		in.MediaType = c.Manifest.MediaType // an OCI manifest may leave it out
	}
	if in.SchemaVersion != 2 || in.Config == nil || in.Manifests != nil || in.MediaType != manifestOCI && in.MediaType != manifestDocker {
		return misfit("it isn't the manifest of one image")
	}
	if in.MediaType != c.Manifest.MediaType || in.Config.Digest != c.Config.Digest || in.Config.Size != c.Config.Size {
		return misfit("the catalog says something else about the image")
	}
	out := ImageManifest{MediaType: in.MediaType, Config: *in.Config}
	if out.Config.Size > MaxDocument {
		return misfit("the config is too large")
	}
	if !digestRE.MatchString(out.Config.Digest) || out.Config.Size < 0 {
		return misfit("the config has no digest or size")
	}
	sizes := map[string]int64{out.Config.Digest: out.Config.Size}
	for _, d := range in.Layers {
		size, seen := sizes[d.Digest]
		if !digestRE.MatchString(d.Digest) || d.Size < 0 || seen && size != d.Size {
			return misfit("a layer has no digest or size")
		}
		if !seen {
			sizes[d.Digest] = d.Size
			out.Layers = append(out.Layers, d)
		}
	}
	return out, nil
}

// CheckConfig checks that the config of an image is for the platform of import n.
func (a ArtifactImport) CheckConfig(n int, config []byte) error {
	var in struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant"`
	}
	if err := json.Unmarshal(config, &in); err != nil {
		return invalid(ImportField(n, "platform_manifest_digest"), "it has no config")
	}
	have := in.OS + "/" + in.Architecture
	if in.Variant != "" {
		have += "/" + in.Variant
	}
	if !fits(a.Platform, have) {
		return invalid(ImportField(n, "platform"), "the image is for another platform")
	}
	return nil
}

// DigestOf returns the digest of an object.
func DigestOf(raw []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) }
