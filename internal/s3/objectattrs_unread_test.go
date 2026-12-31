//go:build integration

package s3_test

import (
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("GetObjectAttributes of an object with a part whose head cannot be read", cephtest.CheckCluster, func() {
	It("answers the failure's status with the error document alone, and lists the parts once the head is read", func(ctx SpecContext) {
		w := newWriteWorld(ctx, cephlink.Release())
		id := w.initUpload(w.alice, "/plain/k")
		etags := make([]string, 0, 2)
		for n, body := range []string{strings.Repeat("a", 5<<20), "b"} {
			rec := w.send(w.alice, http.MethodPut, "/plain/k?uploadId="+id+"&partNumber="+string(rune('1'+n)), body)
			Expect(rec.Code).To(Equal(200), rec.Body.String())
			etags = append(etags, md5Hex(body))
		}
		rec := w.send(w.alice, http.MethodPost, "/plain/k?uploadId="+id, completion(etags...))
		Expect(rec.Code).To(Equal(200), rec.Body.String())
		ask := func() (int, string) {
			rec := w.send(w.alice, http.MethodGet, "/plain/k?attributes", "", "X-Amz-Object-Attributes", "ETag,ObjectParts,ObjectSize")
			return rec.Code, rec.Body.String()
		}
		_, whole := ask()
		Expect(whole).To(ContainSubstring("<PartNumber>2</PartNumber><Size>1</Size>"))

		second := func(o cephtap.Op) bool { return strings.HasSuffix(o.OID, "__"+meta.NSMultipart+"_k."+id+".2") }
		for why, want := range map[cephtap.Refusal]struct {
			status int
			code   string
		}{
			cephtap.EIO:       {http.StatusInternalServerError, "UnknownError"},
			cephtap.ETIMEDOUT: {http.StatusRequestTimeout, "RequestTimeout"},
			cephtap.EPERM:     {http.StatusForbidden, "AccessDenied"},
		} {
			arm := w.store.Site.On(cephtap.Reads, second).Refuse(why)
			status, body := ask()
			Expect(arm.Hits()).To(Equal(1))
			Expect(status).To(Equal(want.status), "%s: %s", why, body)
			Expect(body).To(ContainSubstring("<Error><Code>" + want.code + "</Code>"))
			Expect(body).NotTo(ContainSubstring("ObjectParts"))
			Expect(strings.Count(body, "<?xml")).To(Equal(1), body)
		}
		_, body := ask()
		Expect(body).To(Equal(whole))
	})
})
