package cephtest

import (
	"context"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// AwaitWithin is Await under the bounds given, so that the specs can run it
// in milliseconds.
func (d ServiceDeparture) AwaitWithin(ctx context.Context, read func(gomega.Gomega) *ServiceRegistration,
	closeBound, againBound, settle, poll time.Duration,
) *ServiceRegistration {
	return d.await(ctx, read, departureBounds{close: closeBound, again: againBound, settle: settle, poll: poll})
}

// KeptScript is keptScript, for the specs that hold its stdin themselves.
const KeptScript = keptScript

// RunCommand is runCommand, which RadosgwAdmin runs the harness's scripts
// through.
var RunCommand = runCommand

// Deal is the transformer that labels the specs of part.
func Deal(part checkrun.Part) ginkgo.NodeArgsTransformer { return (&dealer{part: part}).deal }
