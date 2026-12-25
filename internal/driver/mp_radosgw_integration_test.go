//go:build integration

package driver_test

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// uploadRadosgw is a radosgw on a world's site, for uploads of the key "k" of
// its bucket "plain".
type uploadRadosgw struct {
	w      *partWorld
	gw     *rgwpause.Gateway
	client *s3.Client
}

func (w *partWorld) radosgw(ctx context.Context) *uploadRadosgw {
	GinkgoHelper()
	gw, client := startRadosgw(ctx, w.c)
	return &uploadRadosgw{w: w, gw: gw, client: client}
}

// completes completes up over parts and returns the version radosgw made of
// it, "" for the null version, with what it answered.
func (g *uploadRadosgw) completes(ctx context.Context, up *op.Upload, parts ...op.CompletePart) (string, error) {
	named := &types.CompletedMultipartUpload{}
	for _, p := range parts {
		named.Parts = append(named.Parts, types.CompletedPart{PartNumber: aws.Int32(int32(p.Number)), ETag: aws.String(p.ETag)}) //nolint:gosec // a part number
	}
	out, err := g.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String("plain"), Key: aws.String("k"), UploadId: aws.String(up.ID), MultipartUpload: named,
	})
	if err != nil {
		return "", err
	}
	return instanceOf(out.VersionId), nil
}

// instanceOf is the instance a version id of radosgw's names.
func instanceOf(id *string) string {
	if v := aws.ToString(id); v != meta.NullInstance {
		return v
	}
	return ""
}

// dies ends the radosgw once the completions of its index ops have landed, which
// it answers without: each shard answers the listing after them. A spec has two
// radosgw at the most.
func (g *uploadRadosgw) dies(ctx context.Context) {
	GinkgoHelper()
	Expect(g.client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String("plain"), Prefix: aws.String("none")})).Error().NotTo(HaveOccurred())
	g.gw.Kill()
}

// deletes deletes the version instance of the key, and ends the radosgw.
func (g *uploadRadosgw) deletes(ctx context.Context, instance string) {
	GinkgoHelper()
	Expect(g.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("plain"), Key: aws.String("k"), VersionId: aws.String(instance)})).Error().NotTo(HaveOccurred())
	g.dies(ctx)
}

// removing has the radosgw complete up over parts, and returns once the version
// is linked and it is about to send the first request of the meta object's
// removal: the second index prepare, after the version's own.
func (g *uploadRadosgw) removing(ctx context.Context, up *op.Upload, parts ...op.CompletePart) *stall {
	GinkgoHelper()
	s := &stall{g: g, done: make(chan error, 1), hold: g.gw.Hold(rgwpause.At{Pool: g.w.c.Place(rookIndexPool, ""), Step: "exec rgw.bucket_prepare_op", Nth: 2})}
	go func() {
		_, err := g.completes(ctx, up, parts...)
		s.done <- err
	}()
	Expect(s.hold.Reached(ctx)).Error().NotTo(HaveOccurred())
	listed, err := g.client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String("plain")})
	Expect(err).NotTo(HaveOccurred())
	for i := range listed.Versions {
		if v := &listed.Versions[i]; aws.ToString(v.Key) == "k" && aws.ToBool(v.IsLatest) {
			s.instance = instanceOf(v.VersionId)
			return s
		}
	}
	Fail("radosgw lists no current version of k")
	return nil
}

// completesAndDies completes up over parts and ends as a crash does once the
// version is linked, before the meta object's removal. It returns the version.
func (g *uploadRadosgw) completesAndDies(ctx context.Context, up *op.Upload, parts ...op.CompletePart) string {
	GinkgoHelper()
	s := g.removing(ctx, up, parts...)
	g.gw.Kill()
	Eventually(s.done).WithContext(ctx).WithTimeout(soon).WithPolling(10 * time.Millisecond).Should(Receive(HaveOccurred()))
	return s.instance
}

// stall is a completion of a radosgw's that is held, before it writes the
// version's head or before it removes the meta object.
type stall struct {
	// instance is the version's.
	instance string
	g        *uploadRadosgw
	hold     *rgwpause.Hold
	done     chan error
	goOn     sync.Once
	err      error
}

// stalls has the radosgw complete up over parts, and returns once it is about
// to write the head.
func (g *uploadRadosgw) stalls(ctx context.Context, up *op.Upload, parts ...op.CompletePart) *stall {
	GinkgoHelper()
	index, had := indexShardOID(g.w.rec, "k"), map[string]bool{}
	g.w.editPending(index, func(p *rgwcls.PendingEntry, _ time.Duration) bool {
		had[p.Tag] = true
		return false
	})
	s := &stall{g: g, done: make(chan error, 1), hold: g.gw.Hold(rgwpause.At{Pool: g.w.c.Place(testDataPool, ""), Step: "setxattr " + meta.AttrManifest})}
	go func() {
		_, err := g.completes(ctx, up, parts...)
		s.done <- err
	}()
	head, err := s.hold.Reached(ctx)
	Expect(err).NotTo(HaveOccurred())
	// The class stamped the version's op by the OSD's clock. As the ops of the
	// world's own gateways, it gets the spec's time.
	g.w.editPending(index, func(p *rgwcls.PendingEntry, _ time.Duration) bool {
		if had[p.Tag] {
			return false
		}
		p.Info.Timestamp = g.w.clock.Now()
		return true
	})
	name, _ := strings.CutPrefix(head.Object, g.w.rec.Info.Bucket.Marker+"_")
	if instance, ok := strings.CutPrefix(name, "_:"); ok {
		s.instance = strings.TrimSuffix(instance, "_k")
	}
	return s
}

// ends lets the completion go on, and returns what the radosgw answers. It ends
// the radosgw, as a spec has two at the most.
func (s *stall) ends(ctx context.Context) error {
	GinkgoHelper()
	s.goOn.Do(func() {
		Expect(s.hold.Release()).To(Succeed())
		Eventually(s.done).WithContext(ctx).WithTimeout(soon).WithPolling(10 * time.Millisecond).Should(Receive(&s.err))
		s.g.dies(ctx)
	})
	return s.err
}

// diesUnlinked completes up over parts and ends as a crash does before it links
// the version, which it returns.
func (g *uploadRadosgw) diesUnlinked(ctx context.Context, up *op.Upload, parts ...op.CompletePart) string {
	GinkgoHelper()
	s := g.stalls(ctx, up, parts...)
	link := g.gw.Hold(rgwpause.At{Pool: g.w.c.Place(rookIndexPool, ""), Step: "exec rgw.bucket_link_olh"})
	Expect(s.hold.Release()).To(Succeed())
	Expect(link.Reached(ctx)).Error().NotTo(HaveOccurred())
	g.gw.Kill()
	Eventually(s.done).WithContext(ctx).WithTimeout(soon).WithPolling(10 * time.Millisecond).Should(Receive(HaveOccurred()))
	return s.instance
}
