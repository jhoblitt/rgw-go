package driver_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/lock"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// holdLock makes another client, client.999, the holder of the
// RGWCompleteMultipart lock on the meta object oid, as a completion running
// on another gateway holds it.
func holdLock(ctx context.Context, c cluster, oid string) {
	GinkgoHelper()
	p, err := c.Pool(ctx, extraPoolName, "")
	Expect(err).NotTo(HaveOccurred())
	w := radosclient.NewWriteOp()
	lock.LockExisting(w, "RGWCompleteMultipart", "", "", 10*time.Minute, denc.Squid)
	_, err = p.Write(ctx, oid, w, radosclient.OpFlagNone)
	Expect(err).NotTo(HaveOccurred())
	editOn(c, extraPoolName, "", oid, func(o *stored) {
		info := lock.DecodeInfo(denc.NewDecoder(o.Xattrs["lock.RGWCompleteMultipart"]))
		for id, li := range info.Lockers {
			delete(info.Lockers, id)
			id.Locker.Num = 999
			info.Lockers[id] = li
		}
		o.Xattrs["lock.RGWCompleteMultipart"] = encode(info)
	})
}

// releaseLock drops every holder of the RGWCompleteMultipart lock on the meta
// object oid.
func releaseLock(c cluster, oid string) {
	GinkgoHelper()
	editOn(c, extraPoolName, "", oid, func(o *stored) { delete(o.Xattrs, "lock.RGWCompleteMultipart") })
}

// lockedOnce leaves the meta object oid as a completion or an abort that
// ended leaves it, its RGWCompleteMultipart lock taken and released: the
// lock's xattr, with no holder.
func lockedOnce(c cluster, oid string) {
	GinkgoHelper()
	editOn(c, extraPoolName, "", oid, func(o *stored) { o.Xattrs["lock.RGWCompleteMultipart"] = encode(lock.Info{Type: lock.TypeExclusive}) })
}
