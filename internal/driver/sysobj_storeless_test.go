package driver

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// describeSteps names an op's steps as the specs compare them.
func describeSteps(steps []radosclient.Step) []string {
	var out []string
	for _, st := range steps {
		switch s := st.(type) {
		case *radosclient.CreateStep:
			out = append(out, fmt.Sprintf("create(exclusive=%t)", s.Exclusive))
		case *radosclient.RemoveStep:
			out = append(out, "remove")
		case *radosclient.StepFlagsStep:
			out = append(out, fmt.Sprintf("flags(%#x)", uint32(s.Flags)))
		case *radosclient.ExecStep:
			out = append(out, "exec("+s.Class+"."+s.Method+")")
		case *radosclient.WriteFullStep:
			out = append(out, "write_full("+string(s.Data)+")")
		case *radosclient.SetXattrStep:
			out = append(out, "setxattr("+s.Name+")")
		case *radosclient.RmXattrStep:
			out = append(out, "rmxattr("+s.Name+")")
		default:
			out = append(out, fmt.Sprintf("%T", st))
		}
	}
	return out
}

// cacheEnabled reports whether c is enabled.
func cacheEnabled(c *objectCache) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.enabled
}

var _ = Describe("newWriteVersion", func() {
	It("is version 1 with generate_new_write_ver's tag, an underscore and 23 random characters", func() {
		v := newWriteVersion()
		Expect(v.Ver).To(BeEquivalentTo(1))
		Expect(v.Tag).To(MatchRegexp(`^_[A-Za-z0-9_-]{23}$`), "append_rand_alpha with TAG_LEN 24, rgw_common.h:1621-1628")
		Expect(newWriteVersion().Tag).NotTo(Equal(v.Tag))
	})
})

// knownVersion is a version a tracker read before.
var knownVersion = meta.ObjVersion{Ver: 3, Tag: "t"}

var _ = Describe("objv", func() {
	It("reads the version, checking it first when one was read before", func() {
		rop := radosclient.NewReadOp()
		(&objv{}).prepareRead(rop, denc.Squid)
		Expect(describeSteps(rop.Steps())).To(Equal([]string{"exec(version.read)"}))
		rop = radosclient.NewReadOp()
		(&objv{read: knownVersion}).prepareRead(rop, denc.Squid)
		Expect(describeSteps(rop.Steps())).To(Equal([]string{"exec(version.check_conds)", "exec(version.read)"}), "rgw_rados.cc:158-167")
	})

	DescribeTable("prepares a write and applies it as RGWObjVersionTracker does",
		func(v objv, steps []string, after meta.ObjVersion) {
			wop := radosclient.NewWriteOp()
			v.prepareWrite(wop, denc.Squid)
			Expect(describeSteps(wop.Steps())).To(Equal(steps), "rgw_rados.cc:169-183")
			v.applyWrite()
			Expect(v.read).To(Equal(after), "rgw_rados.cc:185-197")
			Expect(v.write).To(BeZero())
		},
		Entry("checked and incremented: the read version moves on by one",
			objv{read: knownVersion}, []string{"exec(version.check_conds)", "exec(version.inc)"}, meta.ObjVersion{Ver: 4, Tag: "t"}),
		Entry("checked and set: the read version becomes the written one",
			objv{read: knownVersion, write: meta.ObjVersion{Ver: 1, Tag: "n"}}, []string{"exec(version.check_conds)", "exec(version.set)"}, meta.ObjVersion{Ver: 1, Tag: "n"}),
		Entry("set unchecked", objv{write: meta.ObjVersion{Ver: 1, Tag: "n"}}, []string{"exec(version.set)"}, meta.ObjVersion{Ver: 1, Tag: "n"}),
		Entry("incremented unchecked: the version it reached is unknown", objv{}, []string{"exec(version.inc)"}, meta.ObjVersion{}),
	)
})
