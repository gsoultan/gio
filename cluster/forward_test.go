package cluster

import (
	"net/http"
	"reflect"
	"testing"
)

func TestForwardedMetadataNames(t *testing.T) {
	from := http.Header{"X-Amz-Meta-Foo-Bar": {"1"}, "X-Amz-Meta-é": {"2"}, "Etag": {"3"}}
	to := http.Header{}
	metaNames(to, from)
	if want := (http.Header{"X-Amz-Meta-foo-bar": {"1"}, "X-Amz-Meta-é": {"2"}}); !reflect.DeepEqual(to, want) {
		t.Errorf("got %v, want %v", to, want)
	}
	if want := (http.Header{"Etag": {"3"}}); !reflect.DeepEqual(from, want) {
		t.Errorf("left %v, want %v", from, want)
	}
}
