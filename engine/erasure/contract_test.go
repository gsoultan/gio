package erasure_test

import (
	"testing"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/enginetest"
	"github.com/gsoultan/gio/engine/erasure"
)

const contracts = "../../testdata/engine"

func TestEngineContract(t *testing.T) {
	enginetest.RunEngine(t, contracts, func(testing.TB) engine.Engine {
		c := enginetest.NewCluster(6)
		return &erasure.Engine{T: c, P: c, Data: 4, Parity: 2}
	})
}

func TestErasureContract(t *testing.T) { enginetest.RunErasure(t, contracts, nil) }
