// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

// Package imageverify extracts the images a stage's rendered objects reference
// (of containers and image volumes), matches them against cluster
// ImageVerificationPolicies, and verifies them through a pluggable Verifier — so a
// stage never applies an unverified image.
// The verification engine (sigstore-go) lives behind the Verifier interface; this
// package's core — extraction, glob matching, policy selection — is dependency-free
// and pure.
package imageverify

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
)

// Verifier verifies one image against a policy's authorities and required
// attestations. It resolves the ref to a digest (so the caller can pin it) and
// returns that digest; a verification failure is a non-nil error. Implementations
// hold their own registry keychain and trusted root.
type Verifier interface {
	Verify(ctx context.Context, ref string, authorities []stagesv1.VerificationAuthority, require []stagesv1.AttestationRequirement) (digest string, err error)
}

// SkipAnnotation is the break-glass annotation on a StageSet: its value, a reason,
// bypasses the image-verification gate. Every caller records the bypass where an
// operator sees it, so a deliberate override is never silent.
const SkipAnnotation = "stages.metio.wtf/skip-image-verification"

// VerifyAndPin verifies every container and image-volume image objects reference
// against policies and rewrites each verified image to the digest it verified, in place. With no
// policies and require unset there is nothing to enforce. An image no policy
// governs fails only under require, and not when a policy exempted it by Skip; a
// Skip in one policy never excuses an image from another policy that governs it.
func VerifyAndPin(ctx context.Context, v Verifier, policies []stagesv1.ImageVerificationPolicy, require bool, objects []*unstructured.Unstructured) error {
	if len(policies) == 0 && !require {
		return nil
	}
	pins := map[string]string{}
	for _, ref := range ExtractImages(objects) {
		matched, skipped := Match(policies, ref)
		if len(matched) == 0 {
			if skipped || !require {
				continue
			}
			return fmt.Errorf("image %q matches no ImageVerificationPolicy", ref)
		}
		var digest string
		for i := range matched {
			p := &matched[i]
			d, err := v.Verify(ctx, ref, p.Spec.Authorities, p.Spec.RequireAttestations)
			if err != nil {
				return fmt.Errorf("image %q rejected by ImageVerificationPolicy %q: %w", ref, p.Name, err)
			}
			digest = d
		}
		if digest != "" && digest != ref {
			pins[ref] = digest
		}
	}
	return PinImages(objects, pins)
}

// ExtractImages returns the deduplicated, sorted set of images referenced by the
// pod specs in objects — container, init and ephemeral container images and image
// volume references — across the core kinds that carry a PodSpec. Images inside opaque CRD
// fields are not seen.
func ExtractImages(objects []*unstructured.Unstructured) []string {
	seen := map[string]bool{}
	var out []string
	for _, o := range objects {
		for _, img := range imagesInObject(o) {
			if img != "" && !seen[img] {
				seen[img] = true
				out = append(out, img)
			}
		}
	}
	sort.Strings(out)
	return out
}

// PinImages rewrites every image in objects — of containers and image volumes —
// that appears as a key in pins to its pinned value (name@digest), so the applied
// manifest is byte-pinned to what was verified — a tag can't be swapped between the
// check and the apply.
func PinImages(objects []*unstructured.Unstructured, pins map[string]string) error {
	if len(pins) == 0 {
		return nil
	}
	for _, o := range objects {
		err := visitImages(o, func(ref string) string {
			if pinned, ok := pins[ref]; ok {
				return pinned
			}
			return ref
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func imagesInObject(o *unstructured.Unstructured) []string {
	var imgs []string
	_ = visitImages(o, func(ref string) string {
		imgs = append(imgs, ref)
		return ref
	})
	return imgs
}

// visitImages calls visit with every image reference in o's pod spec — each
// container, init container and ephemeral container image and each image volume's
// reference — and stores the value visit returns in its place when it differs.
// Elements of an unexpected shape are skipped, and a list is written back only when
// one of its elements changed.
func visitImages(o *unstructured.Unstructured, visit func(ref string) string) error {
	base := podSpecPath(o.GetKind())
	if base == nil {
		return nil
	}
	for _, field := range []string{"containers", "initContainers", "ephemeralContainers", "volumes"} {
		path := append(append([]string{}, base...), field)
		list, found, err := unstructured.NestedSlice(o.Object, path...)
		if !found || err != nil {
			continue
		}
		changed := false
		for i := range list {
			m, ok := list[i].(map[string]any)
			if !ok {
				continue
			}
			holder, key := m, "image"
			if field == "volumes" {
				if holder, ok = m["image"].(map[string]any); !ok {
					continue
				}
				key = "reference"
			}
			ref, ok := holder[key].(string)
			if !ok {
				continue
			}
			if next := visit(ref); next != ref {
				holder[key] = next
				changed = true
			}
		}
		if changed {
			if err := unstructured.SetNestedSlice(o.Object, list, path...); err != nil {
				return err
			}
		}
	}
	return nil
}

// podSpecPath returns the object-relative path to the PodSpec for a workload kind,
// or nil for a kind that carries none. A PodTemplate creates no pods, yet its
// images are what a controller reading it runs, so it is gated like a workload.
func podSpecPath(kind string) []string {
	switch kind {
	case "Pod":
		return []string{"spec"}
	case "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "ReplicationController", "Job":
		return []string{"spec", "template", "spec"}
	case "PodTemplate":
		return []string{"template", "spec"}
	case "CronJob":
		return []string{"spec", "jobTemplate", "spec", "template", "spec"}
	default:
		return nil
	}
}

// Match reports the policies that govern imageRef — those whose Images glob matches
// the ref (without its tag/digest) and whose own Skip does not — and whether some
// policy explicitly skipped it.
//
// Skip is scoped to the policy that declares it: a policy exempts an image from
// ITS OWN authorities, never from another policy's. Otherwise adding a narrow skip
// to one policy would silently disarm every other policy covering the same image,
// which is the opposite of what an author adding an exemption expects. The skipped
// flag therefore only matters when nothing else governs the ref, where it tells the
// caller the exemption was deliberate rather than an oversight its deny-by-default
// posture should catch.
func Match(policies []stagesv1.ImageVerificationPolicy, imageRef string) (matched []stagesv1.ImageVerificationPolicy, skipped bool) {
	name := refName(imageRef)
	for i := range policies {
		p := &policies[i]
		if !anyGlob(p.Spec.Images, name) {
			continue
		}
		if anyGlob(p.Spec.Skip, name) {
			skipped = true
			continue
		}
		matched = append(matched, *p)
	}
	return matched, skipped
}

// refName strips the tag and/or digest from an image ref, leaving the repository
// path the globs match against. "reg.io/app:1.2@sha256:ab" -> "reg.io/app".
func refName(ref string) string {
	if at := strings.IndexByte(ref, '@'); at >= 0 {
		ref = ref[:at]
	}
	// A ':' after the last '/' is a tag (a ':' before it is a registry port).
	if slash := strings.LastIndexByte(ref, '/'); slash >= 0 {
		if colon := strings.IndexByte(ref[slash:], ':'); colon >= 0 {
			return ref[:slash+colon]
		}
		return ref
	}
	if before, _, found := strings.Cut(ref, ":"); found {
		return before
	}
	return ref
}

func anyGlob(patterns []string, s string) bool {
	for _, p := range patterns {
		if globMatch(p, s) {
			return true
		}
	}
	return false
}

// globMatch matches s against a glob supporting `*` (any run of non-'/' characters)
// and `**` (any run including '/'). Everything else is literal.
func globMatch(pattern, s string) bool {
	re, err := regexp.Compile(globToRegexp(pattern))
	if err != nil {
		return false
	}
	return re.MatchString(s)
}

func globToRegexp(pattern string) string {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; c {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				b.WriteString(".*")
				i++
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return b.String()
}
