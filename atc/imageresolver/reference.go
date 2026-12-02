package imageresolver

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/concourse/concourse/atc"
)

// ErrMissingRepository is returned when a registry-image source names no
// repository, so there is nothing to ask a registry about.
var ErrMissingRepository = errors.New("missing repository in source")

// Reference is an image by repository and either a tag to resolve (empty for
// "latest") or, for a reference parsed from "repository@sha256:…", the digest
// it already carries. Auth is the basic auth a registry-image source carries,
// nil when it carries none. Insecure is the source's insecure: true, which
// lets the registry be spoken to over plain HTTP.
type Reference struct {
	Repository string
	Tag        string
	Digest     string
	Auth       *BasicAuth
	Insecure   bool
}

// ErrSourceNotResolvedNatively is returned for a registry-image source that
// sets a field the native resolve does not implement, which only the
// registry-image resource's own check can honour.
var ErrSourceNotResolvedNatively = errors.New("source sets fields the native registry resolve does not implement")

// nativeSourceFields are the registry-image source fields the native resolve
// implements, each with the type it reads the field as. Every other field of
// the registry-image resource (ca_certs, registry_mirror, the aws_* fields
// for ECR, tag_regex, semver_constraint, variant, pre_releases, platform,
// content_trust, …) changes what its check does or which versions it
// reports, so a source that sets one is not resolved natively, unless it is
// one of ignorableSourceFields.
var nativeSourceFields = map[string]func(any) bool{
	"repository": isString,
	"tag":        isString,
	"username":   isString,
	"password":   isString,
	"insecure":   isBool,
}

// ignorableSourceFields are registry-image source fields that change nothing
// a check reports, so the native resolve may leave them unread. debug only
// makes the resource log more. Every field not here or in nativeSourceFields
// is treated as changing the answer, platform included.
var ignorableSourceFields = map[string]bool{
	"debug": true,
}

func isString(v any) bool { _, ok := v.(string); return ok }
func isBool(v any) bool   { _, ok := v.(bool); return ok }

// ResolvesNatively reports whether the native resolve implements the whole of
// a registry-image source, so that resolving its tag to a digest answers the
// check the registry-image resource would run. It is the one predicate every
// native resolution path asks, and a source it refuses gets that resource's
// ordinary check instead. The source must already have had its ((var))
// references evaluated.
func ResolvesNatively(source atc.Source) bool {
	return len(SourceFieldsNotResolvedNatively(source)) == 0
}

// SourceFieldsNotResolvedNatively returns, sorted, the fields of a
// registry-image source that keep it from being resolved natively: a field
// the native resolve does not implement, set to anything but its zero value
// (nil, "", false, 0, or an empty list or map, which the resource treats as
// unset), and a field it implements whose value is not of the type it reads,
// such as a numeric tag.
func SourceFieldsNotResolvedNatively(source atc.Source) []string {
	var fields []string
	for field, value := range source {
		if isType, known := nativeSourceFields[field]; known {
			if value != nil && !isType(value) {
				fields = append(fields, field)
			}
			continue
		}
		if ignorableSourceFields[field] {
			continue
		}
		if !isZero(value) {
			fields = append(fields, field)
		}
	}
	sort.Strings(fields)
	return fields
}

func isZero(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Slice, reflect.Map:
		return v.Len() == 0
	default:
		return v.IsZero()
	}
}

// ReferenceFromSource reads the registry-image source conventions once for
// every native resolution path: repository, tag, username/password and
// insecure. A source that sets any other field is refused with
// ErrSourceNotResolvedNatively (callers ask ResolvesNatively first). The
// source must already have had its ((var)) references evaluated.
func ReferenceFromSource(source atc.Source) (Reference, error) {
	repository, _ := source["repository"].(string)
	if repository == "" {
		return Reference{}, ErrMissingRepository
	}

	if fields := SourceFieldsNotResolvedNatively(source); len(fields) > 0 {
		return Reference{}, fmt.Errorf("%w: %s", ErrSourceNotResolvedNatively, strings.Join(fields, ", "))
	}

	tag, _ := source["tag"].(string)

	var auth *BasicAuth
	if username, ok := source["username"].(string); ok && username != "" {
		password, _ := source["password"].(string)
		auth = &BasicAuth{
			Username: username,
			Password: password,
		}
	}

	insecure, _ := source["insecure"].(bool)

	return Reference{Repository: repository, Tag: tag, Auth: auth, Insecure: insecure}, nil
}

// Resolve asks the resolver for the digest the reference currently names. A
// reference that already carries a digest is its own answer.
func (ref Reference) Resolve(ctx context.Context, resolver Resolver) (string, error) {
	if ref.Digest != "" {
		return ref.Digest, nil
	}
	return resolver.Resolve(ctx, ref.Repository, ref.Tag, Options{Auth: ref.Auth, Insecure: ref.Insecure})
}

// ParseReference reads an image reference such as "redis:7", "myrepo/myimage",
// "registry:5000/repo" or "host/repo@sha256:…" into its parts, having stripped
// any Concourse-internal prefix. A reference with a digest keeps it and has no
// tag; one without a tag defaults to "latest".
func ParseReference(image string) Reference {
	image = atc.StripImageRefPrefix(image)

	if repository, digest, found := strings.Cut(image, "@"); found {
		return Reference{Repository: repository, Digest: digest}
	}

	// Handle images with ports in registry (e.g. "registry:5000/repo:tag")
	lastColon := strings.LastIndex(image, ":")
	lastSlash := strings.LastIndex(image, "/")

	if lastColon > lastSlash && lastColon > 0 {
		return Reference{Repository: image[:lastColon], Tag: image[lastColon+1:]}
	}
	return Reference{Repository: image, Tag: "latest"}
}

// Pin returns a digest-pinned reference, "repository@sha256:…", for the image.
//
// An image that already carries a digest is returned exactly as given, prefix
// included, and the registry is not asked. Otherwise the Concourse-internal
// prefix is stripped, the tag is resolved to the digest it currently names,
// and the two are rejoined.
func Pin(ctx context.Context, resolver Resolver, image string) (string, error) {
	if strings.Contains(image, "@sha256:") {
		return image, nil
	}

	ref := ParseReference(image)
	digest, err := ref.Resolve(ctx, resolver)
	if err != nil {
		return "", err
	}

	return ref.Repository + "@" + digest, nil
}
