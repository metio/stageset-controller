// SPDX-FileCopyrightText: The stageset-controller Authors
// SPDX-License-Identifier: 0BSD

package cli

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/spf13/pflag"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	stagesv1 "github.com/metio/stageset-controller/api/v1"
	"github.com/metio/stageset-controller/internal/imageverify"
	"github.com/metio/stageset-controller/internal/imageverify/sigstore"
)

// imageGateOptions mirrors the controller's image-verification flags, so a diff or
// apply verifies and pins images under the same rules the cluster enforces.
type imageGateOptions struct {
	require          bool
	trustedRoot      string
	insecureRegistry []string
}

func addImageGateFlags(fs *pflag.FlagSet, g *imageGateOptions) {
	fs.BoolVar(&g.require, "require-image-verification", false, "Match a controller run with --require-image-verification: refuse a container image no ImageVerificationPolicy governs.")
	fs.StringVar(&g.trustedRoot, "image-verification-trusted-root", "", "Path to a Sigstore trusted_root.json for keyless verification; empty fetches the public Sigstore root over TUF.")
	fs.StringArrayVar(&g.insecureRegistry, "image-verification-insecure-registry", nil, "Registry host reached over plain HTTP while fetching image signatures; repeatable.")
}

// imageGate runs the controller's image-verification gate for the stages of one
// command run. It lists the ImageVerificationPolicies and builds the verifier at
// most once, and only when a stage renders a container image.
type imageGate struct {
	o        *options
	reader   client.Reader
	opts     imageGateOptions
	policies []stagesv1.ImageVerificationPolicy
	listed   bool
	verifier imageverify.Verifier
}

func (o *options) newImageGate(c client.Reader, g imageGateOptions) *imageGate {
	return &imageGate{o: o, reader: c, opts: g, verifier: o.imageVerifier}
}

// gateStage verifies and pins one stage's rendered objects in place, as the
// controller does before it applies them. The policies are read with the caller's
// own credentials, as the controller reads them as itself; a failed list is an
// error and never reads as "no policies". The break-glass annotation bypasses the
// gate where the controller would honor it: for a value it has not recorded, or for
// the artifact digest the recorded value covers. digest is empty for a local render.
func (g *imageGate) gateStage(ctx context.Context, ss *stagesv1.StageSet, stage, digest string, objects []*unstructured.Unstructured) error {
	if len(imageverify.ExtractImages(objects)) == 0 {
		return nil
	}
	if imageverify.BypassPending(ss) || imageverify.BypassCovers(ss, stage, digest) {
		fmt.Fprintf(g.o.streams.ErrOut, "warning: image verification skipped for stage %q by break-glass annotation %s: %s\n",
			stage, imageverify.SkipAnnotation, ss.Annotations[imageverify.SkipAnnotation])
		return nil
	}
	if !g.listed {
		var list stagesv1.ImageVerificationPolicyList
		if err := g.reader.List(ctx, &list); err != nil {
			return fmt.Errorf("stage %q: image verification: list ImageVerificationPolicies: %w", stage, err)
		}
		g.policies, g.listed = list.Items, true
	}
	if g.verifier == nil {
		g.verifier = sigstore.New(
			sigstore.WithTrustedRootPath(g.opts.trustedRoot),
			sigstore.WithInsecureRegistries(g.opts.insecureRegistry),
			sigstore.WithLogger(slog.New(slog.NewTextHandler(g.o.streams.ErrOut, nil))),
		)
	}
	if err := imageverify.VerifyAndPin(ctx, g.verifier, g.policies, g.opts.require, objects); err != nil {
		return fmt.Errorf("stage %q: image verification: %w", stage, imageverify.ExplainSpentBypass(ss, err))
	}
	return nil
}
