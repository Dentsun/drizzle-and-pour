package harness

import (
	"testing"
	"time"
)

func TestNewestSample_PicksTheLatestAcrossSeries(t *testing.T) {
	body := []byte(`{"status":"success","data":{"resultType":"matrix","result":[
		{"metric":{"job":"recon","invariant":"INV-8"},"values":[[1765000000.5,"0"],[1765000015.5,"1"]]},
		{"metric":{"job":"recon-old","invariant":"INV-8"},"values":[[1765000010,"0"]]}]}}`)
	v, at, ok, err := newestSample(body)
	if err != nil || !ok || v != "1" || !at.Equal(time.UnixMilli(1765000015500)) {
		t.Fatalf("got %q at %s (ok %v, err %v), want 1 at %s", v, at, ok, err, time.UnixMilli(1765000015500))
	}
}

func TestNewestSample_NoSeriesIsNotOK(t *testing.T) {
	v, _, ok, err := newestSample([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
	if err != nil || ok || v != "" {
		t.Fatalf("got %q ok %v err %v, want nothing and no error", v, ok, err)
	}
}

func TestNewestSample_ErrorStatusIsAnError(t *testing.T) {
	if _, _, _, err := newestSample([]byte(`{"status":"error","error":"parse error"}`)); err == nil {
		t.Fatal("an error reply parsed, want an error")
	}
}
