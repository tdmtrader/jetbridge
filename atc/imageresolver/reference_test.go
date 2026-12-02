package imageresolver_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/concourse/concourse/atc"
	"github.com/concourse/concourse/atc/imageresolver"
	"github.com/concourse/concourse/atc/imageresolver/imageresolvertesting"
)

func TestReferenceFromSource(t *testing.T) {
	ref, err := imageresolver.ReferenceFromSource(atc.Source{
		"repository": "registry.example/team/tool",
		"tag":        "v2",
		"username":   "user",
		"password":   "secret",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ref.Repository != "registry.example/team/tool" || ref.Tag != "v2" {
		t.Fatalf("unexpected reference %+v", ref)
	}
	if ref.Auth == nil || ref.Auth.Username != "user" || ref.Auth.Password != "secret" {
		t.Fatalf("unexpected auth %+v", ref.Auth)
	}
}

func TestReferenceFromSource_InsecureReachesTheResolver(t *testing.T) {
	ref, err := imageresolver.ReferenceFromSource(atc.Source{"repository": "registry.example/tool", "insecure": true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ref.Insecure {
		t.Fatalf("insecure: true was not read, got %+v", ref)
	}

	resolver := &imageresolvertesting.FakeResolver{}
	resolver.ResolveReturns("sha256:ab", nil)
	if _, err := ref.Resolve(context.Background(), resolver); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, _, _, opts := resolver.ResolveArgsForCall(0); !opts.Insecure {
		t.Fatalf("the resolver was not told the registry is insecure, got %+v", opts)
	}

	plain, err := imageresolver.ReferenceFromSource(atc.Source{"repository": "registry.example/tool"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plain.Insecure {
		t.Fatalf("a source without insecure is secure, got %+v", plain)
	}
}

func TestSourceFieldsNotResolvedNatively(t *testing.T) {
	for name, tc := range map[string]struct {
		source atc.Source
		want   []string
	}{
		"plain":                  {atc.Source{"repository": "tool", "tag": "v1"}, nil},
		"auth and insecure":      {atc.Source{"repository": "tool", "username": "u", "password": "p", "insecure": true}, nil},
		"insecure false":         {atc.Source{"repository": "tool", "insecure": false}, nil},
		"empty tag":              {atc.Source{"repository": "tool", "tag": ""}, nil},
		"no repository":          {atc.Source{}, nil},
		"semver_constraint":      {atc.Source{"repository": "tool", "semver_constraint": "~1.2"}, []string{"semver_constraint"}},
		"ca_certs":               {atc.Source{"repository": "tool", "ca_certs": []any{"-----BEGIN CERTIFICATE-----"}}, []string{"ca_certs"}},
		"several, sorted":        {atc.Source{"repository": "tool", "tag_regex": "^1", "aws_region": "us-east-1", "registry_mirror": map[string]any{"host": "m"}}, []string{"aws_region", "registry_mirror", "tag_regex"}},
		"zero values are unset":  {atc.Source{"repository": "tool", "debug": false, "ca_certs": []any{}, "tag_regex": "", "registry_mirror": map[string]any{}, "variant": nil}, nil},
		"debug is ignorable":     {atc.Source{"repository": "tool", "debug": true}, nil},
		"platform is not":        {atc.Source{"repository": "tool", "debug": true, "platform": map[string]any{"architecture": "arm64"}}, []string{"platform"}},
		"numeric tag":            {atc.Source{"repository": "tool", "tag": float64(7)}, []string{"tag"}},
		"insecure not a boolean": {atc.Source{"repository": "tool", "insecure": "true"}, []string{"insecure"}},
	} {
		got := imageresolver.SourceFieldsNotResolvedNatively(tc.source)
		if len(got) != len(tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%s: got %v, want %v", name, got, tc.want)
				break
			}
		}
		if imageresolver.ResolvesNatively(tc.source) != (len(tc.want) == 0) {
			t.Errorf("%s: ResolvesNatively disagrees with the fields %v", name, got)
		}
	}
}

func TestReferenceFromSource_RefusesASourceItDoesNotUnderstand(t *testing.T) {
	_, err := imageresolver.ReferenceFromSource(atc.Source{"repository": "tool", "semver_constraint": "~1.2"})
	if !errors.Is(err, imageresolver.ErrSourceNotResolvedNatively) {
		t.Fatalf("want ErrSourceNotResolvedNatively, got %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "semver_constraint") {
		t.Fatalf("the error should name the field, got %v", err)
	}
}

func TestReferenceFromSource_NoTagNoAuth(t *testing.T) {
	ref, err := imageresolver.ReferenceFromSource(atc.Source{"repository": "tool"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ref.Tag != "" {
		t.Fatalf("tag should stay empty for the resolver to default, got %q", ref.Tag)
	}
	if ref.Auth != nil {
		t.Fatalf("a source without a username carries no auth, got %+v", ref.Auth)
	}
}

func TestReferenceFromSource_EmptyUsernameIsNoAuth(t *testing.T) {
	ref, err := imageresolver.ReferenceFromSource(atc.Source{"repository": "tool", "username": "", "password": "x"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ref.Auth != nil {
		t.Fatalf("an empty username carries no auth, got %+v", ref.Auth)
	}
}

func TestReferenceFromSource_MissingRepository(t *testing.T) {
	for name, source := range map[string]atc.Source{
		"absent":     {"tag": "v1"},
		"empty":      {"repository": ""},
		"not-string": {"repository": 7},
	} {
		if _, err := imageresolver.ReferenceFromSource(source); !errors.Is(err, imageresolver.ErrMissingRepository) {
			t.Errorf("%s: want ErrMissingRepository, got %v", name, err)
		}
	}
}

func TestParseReference(t *testing.T) {
	for image, want := range map[string]imageresolver.Reference{
		"redis:7":                            {Repository: "redis", Tag: "7"},
		"myrepo/myimage":                     {Repository: "myrepo/myimage", Tag: "latest"},
		"registry:5000/repo":                 {Repository: "registry:5000/repo", Tag: "latest"},
		"registry:5000/repo:tag":             {Repository: "registry:5000/repo", Tag: "tag"},
		"docker:///myrepo/myimage:v1":        {Repository: "myrepo/myimage", Tag: "v1"},
		"raw:///registry.example/tool":       {Repository: "registry.example/tool", Tag: "latest"},
		"host/repo@sha256:ab":                {Repository: "host/repo", Digest: "sha256:ab"},
		"docker:///host:5000/repo@sha256:ab": {Repository: "host:5000/repo", Digest: "sha256:ab"},
	} {
		if got := imageresolver.ParseReference(image); got != want {
			t.Errorf("%q: got %+v, want %+v", image, got, want)
		}
	}
}

func TestPin(t *testing.T) {
	resolver := &imageresolvertesting.FakeResolver{}
	resolver.ResolveStub(func(_ context.Context, repository, tag string, opts imageresolver.Options) (string, error) {
		if opts != (imageresolver.Options{}) {
			t.Fatalf("a bare reference carries no auth and is not insecure, got %+v", opts)
		}
		return "sha256:" + repository + "-" + tag, nil
	})

	pinned, err := imageresolver.Pin(context.Background(), resolver, "docker:///redis:7")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pinned != "redis@sha256:redis-7" {
		t.Fatalf("got %q", pinned)
	}
}

func TestPin_AlreadyPinnedIsReturnedUntouched(t *testing.T) {
	resolver := &imageresolvertesting.FakeResolver{}
	image := "docker:///myrepo/mydb@sha256:abc123"
	pinned, err := imageresolver.Pin(context.Background(), resolver, image)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pinned != image {
		t.Fatalf("got %q, want %q", pinned, image)
	}
	if resolver.ResolveCallCount() != 0 {
		t.Fatalf("the registry was asked %d times about a pinned reference", resolver.ResolveCallCount())
	}
}

func TestPin_ResolveFailure(t *testing.T) {
	resolver := &imageresolvertesting.FakeResolver{}
	resolver.ResolveReturns("", errors.New("UNAUTHORIZED"))
	if _, err := imageresolver.Pin(context.Background(), resolver, "private/tool:1"); err == nil || err.Error() != "UNAUTHORIZED" {
		t.Fatalf("want the resolver's error, got %v", err)
	}
}

func TestReferenceWithDigestResolvesWithoutTheRegistry(t *testing.T) {
	resolver := &imageresolvertesting.FakeResolver{}
	digest, err := imageresolver.ParseReference("host/repo@sha256:ab").Resolve(context.Background(), resolver)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if digest != "sha256:ab" {
		t.Fatalf("got %q", digest)
	}
	if resolver.ResolveCallCount() != 0 {
		t.Fatalf("the registry was asked %d times about a digest", resolver.ResolveCallCount())
	}
}
