package engine_test

import (
	"testing"

	"github.com/gsoultan/gio/engine"
	"github.com/gsoultan/gio/engine/enginetest"
)

const contracts = "../testdata/engine"

func TestMemContract(t *testing.T) {
	enginetest.RunEngine(t, contracts, func(testing.TB) engine.Engine { return engine.NewMem() })
}

func TestFSContract(t *testing.T) {
	enginetest.RunEngine(t, contracts, func(t testing.TB) engine.Engine {
		f, err := engine.NewFS(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return f
	})
}
