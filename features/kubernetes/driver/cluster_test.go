package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
)

const (
	fakeClusterToken = "service-account-token-of-the-controller"
	testNamespace    = "arr"
	testClaim        = "sonarr-config"
	testNamedVolume  = "pvc-sonarr-config"
)

// fakeVolume is one PersistentVolume of the fake cluster.
type fakeVolume struct{ name, driver, handle string }

// fakeCluster answers the two reads the controller makes in the API of
// Kubernetes: one claim, and the list of the volumes.
type fakeCluster struct {
	// claims holds the annotations of each claim, by "namespace/name".
	claims  map[string]map[string]string
	volumes []fakeVolume
	// broken makes the list of the volumes fail.
	broken bool
	server *httptest.Server
}

// newFakeCluster starts a fake API of Kubernetes over TLS and stops it with the test.
func newFakeCluster(t *testing.T) *fakeCluster {
	t.Helper()
	f := &fakeCluster{claims: map[string]map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/namespaces/{namespace}/persistentvolumeclaims/{name}", f.claim)
	mux.HandleFunc("GET /api/v1/persistentvolumes", f.list)
	f.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer "+fakeClusterToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, req)
	}))
	t.Cleanup(f.server.Close)
	return f
}

// claim answers one PersistentVolumeClaim with its annotations.
func (f *fakeCluster) claim(w http.ResponseWriter, req *http.Request) {
	annotations, found := f.claims[req.PathValue("namespace")+"/"+req.PathValue("name")]
	if !found {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"annotations": annotations}})
}

// list answers the PersistentVolumes: those of a CSI driver, and one of another kind.
func (f *fakeCluster) list(w http.ResponseWriter, _ *http.Request) {
	if f.broken {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	items := []map[string]any{{"metadata": map[string]any{"name": "nfs-share"}, "spec": map[string]any{"nfs": map[string]any{"path": "/"}}}}
	for _, volume := range f.volumes {
		items = append(items, map[string]any{
			"metadata": map[string]any{"name": volume.name},
			"spec":     map[string]any{"csi": map[string]any{"driver": volume.driver, "volumeHandle": volume.handle}},
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
}

// settings writes the certificate and the token of the fake cluster to files
// and returns the options that reach it.
func (f *fakeCluster) settings(t *testing.T) clusterSettings {
	t.Helper()
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.server.Certificate().Raw})
	writeFile(t, filepath.Join(dir, "ca.crt"), string(ca))
	writeFile(t, filepath.Join(dir, "token"), fakeClusterToken+"\n")
	return clusterSettings{url: f.server.URL, tokenFile: filepath.Join(dir, "token"), caFile: filepath.Join(dir, "ca.crt")}
}

// newNamingController returns a controller wired to a fake NAS and a fake
// cluster, and the creation of a volume for the test claim.
func newNamingController(t *testing.T) (*controllerServer, *fakeNAS, *fakeCluster, *csi.CreateVolumeRequest) {
	t.Helper()
	ctrl, nas := newTestController(t)
	cluster := newFakeCluster(t)
	client, err := newClusterClient(cluster.settings(t))
	if err != nil {
		t.Fatalf("newClusterClient: %v", err)
	}
	ctrl.cluster = client
	req := createRequestFor(testVolume)
	req.Parameters[paramClaimName] = testClaim
	req.Parameters[paramClaimNamespace] = testNamespace
	return ctrl, nas, cluster, req
}

// TestCreateVolumeNamedByItsClaim checks that the LUN gets the name its claim
// asks for, and the name of the volume when the claim asks for none.
func TestCreateVolumeNamedByItsClaim(t *testing.T) {
	ctrl, nas, cluster, req := newNamingController(t)
	cluster.claims[testNamespace+"/"+testClaim] = map[string]string{annotationLUNName: testClaim}
	created, err := ctrl.CreateVolume(context.Background(), req)
	if err != nil || created.GetVolume().GetVolumeId() != testNamedVolume {
		t.Fatalf("named volume: %+v, %v", created, err)
	}
	if got := created.GetVolume().GetVolumeContext()[contextTargetIQN]; got != "iqn.2026-12.lan.unas:"+testNamedVolume {
		t.Fatalf("target %q", got)
	}
	// Kubernetes then holds the volume under its own name: a repeated call still gets it.
	cluster.volumes = []fakeVolume{{testVolume, driverName, testNamedVolume}}
	again, err := ctrl.CreateVolume(context.Background(), req)
	if err != nil || again.GetVolume().GetVolumeId() != testNamedVolume || len(nas.volumes) != 1 {
		t.Fatalf("repeated: %+v, %v, %d volumes", again, err, len(nas.volumes))
	}

	cluster.claims[testNamespace+"/"+testClaim] = map[string]string{"other": "annotation"}
	plain, err := ctrl.CreateVolume(context.Background(), req)
	if err != nil || plain.GetVolume().GetVolumeId() != testVolume {
		t.Fatalf("claim that names no LUN: %+v, %v", plain, err)
	}
}

// TestCreateVolumeTakesTheLUNOfThatName checks that a LUN kept on the NAS is
// taken as it is when it has the size asked, and refused with another size.
func TestCreateVolumeTakesTheLUNOfThatName(t *testing.T) {
	ctrl, nas, cluster, req := newNamingController(t)
	cluster.claims[testNamespace+"/"+testClaim] = map[string]string{annotationLUNName: testClaim}
	kept := &volume{Name: testNamedVolume, SizeBytes: 10 << 30, TargetIQN: "iqn.2026-12.lan.unas:" + testNamedVolume, Initiators: []string{}, ActiveInitiators: []string{}}
	nas.volumes[testNamedVolume] = kept
	taken, err := ctrl.CreateVolume(context.Background(), req)
	if err != nil || taken.GetVolume().GetVolumeId() != testNamedVolume || len(nas.volumes) != 1 || nas.volumes[testNamedVolume] != kept {
		t.Fatalf("kept LUN: %+v, %v, %d volumes", taken, err, len(nas.volumes))
	}
	req.CapacityRange.RequiredBytes = 20 << 30
	_, err = ctrl.CreateVolume(context.Background(), req)
	wantCode(t, err, codes.AlreadyExists)
}

// TestCreateVolumeRefusesALUNAnotherVolumeHolds checks that two volumes of
// the cluster never get one LUN, and that the volumes of other drivers do not count.
func TestCreateVolumeRefusesALUNAnotherVolumeHolds(t *testing.T) {
	ctrl, nas, cluster, req := newNamingController(t)
	cluster.claims[testNamespace+"/"+testClaim] = map[string]string{annotationLUNName: testClaim}
	cluster.volumes = []fakeVolume{{"other-driver", "nfs.csi.k8s.io", testNamedVolume}, {"other-lun", driverName, "pvc-radarr-config"}}
	if _, err := ctrl.CreateVolume(context.Background(), req); err != nil {
		t.Fatalf("free LUN: %v", err)
	}
	cluster.volumes = append(cluster.volumes, fakeVolume{"sonarr-by-hand", driverName, testNamedVolume})
	_, err := ctrl.CreateVolume(context.Background(), req)
	wantCode(t, err, codes.AlreadyExists)
	if !strings.Contains(err.Error(), "sonarr-by-hand") {
		t.Fatalf("the refusal must name the volume that holds the LUN: %v", err)
	}
	if len(nas.volumes) != 1 {
		t.Fatalf("%d volumes on the NAS", len(nas.volumes))
	}
}

// TestCreateVolumeRefusesABadLUNName checks the names a claim cannot ask for.
func TestCreateVolumeRefusesABadLUNName(t *testing.T) {
	for _, asked := range []string{"", "Sonarr", "sonarr_config", "../etc", strings.Repeat("a", 60)} {
		ctrl, nas, cluster, req := newNamingController(t)
		cluster.claims[testNamespace+"/"+testClaim] = map[string]string{annotationLUNName: asked}
		_, err := ctrl.CreateVolume(context.Background(), req)
		wantCode(t, err, codes.InvalidArgument)
		if len(nas.volumes) != 0 {
			t.Fatalf("%q: a volume was created", asked)
		}
	}
}

// TestCreateVolumeWhenTheClusterDoesNotAnswer checks that a claim or a list
// that cannot be read creates nothing and is asked again.
func TestCreateVolumeWhenTheClusterDoesNotAnswer(t *testing.T) {
	ctrl, nas, cluster, req := newNamingController(t)
	_, err := ctrl.CreateVolume(context.Background(), req)
	wantCode(t, err, codes.Unavailable)
	cluster.claims[testNamespace+"/"+testClaim] = map[string]string{annotationLUNName: testClaim}
	cluster.broken = true
	_, err = ctrl.CreateVolume(context.Background(), req)
	wantCode(t, err, codes.Unavailable)
	if len(nas.volumes) != 0 {
		t.Fatalf("%d volumes on the NAS", len(nas.volumes))
	}
}

// TestNewClusterClient checks the options the client refuses, and a token Kubernetes refuses.
func TestNewClusterClient(t *testing.T) {
	cluster := newFakeCluster(t)
	good := cluster.settings(t)
	empty := filepath.Join(t.TempDir(), "empty")
	writeFile(t, empty, "\n")
	notPEM := filepath.Join(t.TempDir(), "ca.crt")
	writeFile(t, notPEM, "not a certificate")
	cases := map[string]clusterSettings{
		"-kube-url":        {url: "http://kubernetes.default.svc", tokenFile: good.tokenFile, caFile: good.caFile},
		"-kube-ca-file":    {url: good.url, tokenFile: good.tokenFile, caFile: filepath.Join(t.TempDir(), "missing")},
		"no PEM":           {url: good.url, tokenFile: good.tokenFile, caFile: notPEM},
		"-kube-token-file": {url: good.url, tokenFile: empty, caFile: good.caFile},
	}
	for want, s := range cases {
		if _, err := newClusterClient(s); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: got %v", want, err)
		}
	}
	client, err := newClusterClient(good)
	if err != nil {
		t.Fatalf("newClusterClient: %v", err)
	}
	writeFile(t, good.tokenFile, "another-token\n")
	if _, err := client.volumesOn(context.Background(), testNamedVolume); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("refused token: got %v", err)
	}
}
