package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

type Config struct {
	ArtBase          string
	ArtV2Base        string
	DockerHubBase    string
	RundeckURL       string
	RundeckJobID     string
	RundeckAPIToken  string
	MirrorAll        bool
	AuthHeader       string
	MaxConcurrent    int
	PollInterval     time.Duration
	PollTimeout      time.Duration
}

func getenv(key, def string) string { v := os.Getenv(key); if v == "" { return def }; return v }

func loadConfig() Config {
	all := strings.ToLower(getenv("MIRROR_ALL_ARCH", "true")) == "true"
	maxConc := 3
	fmt.Sscanf(getenv("MAX_CONCURRENT_MIRRORS", "3"), "%d", &maxConc)
	pollInt := 5
	fmt.Sscanf(getenv("POLL_INTERVAL_SECONDS", "5"), "%d", &pollInt)
	pollTout := 600
	fmt.Sscanf(getenv("POLL_TIMEOUT_SECONDS", "600"), "%d", &pollTout)
	return Config{
		ArtBase:         getenv("ART_REGISTRY_BASE", ""),
		ArtV2Base:       getenv("ART_V2_BASE", ""),
		DockerHubBase:   getenv("DOCKERHUB_REGISTRY_BASE", "docker.io"),
		RundeckURL:      getenv("RUNDECK_URL", ""),
		RundeckJobID:    getenv("RUNDECK_JOB_ID", ""),
		RundeckAPIToken: getenv("RUNDECK_API_TOKEN", ""),
		MirrorAll:       all,
		AuthHeader:      getenv("ART_REGISTRY_AUTH_HEADER", ""),
		MaxConcurrent:   maxConc,
		PollInterval:    time.Duration(pollInt) * time.Second,
		PollTimeout:     time.Duration(pollTout) * time.Second,
	}
}

func buildConfig() (*rest.Config, error) {
	if cfg, err := rest.InClusterConfig(); err == nil {
		return cfg, nil
	}
	kubeconfig := os.Getenv("KUBECONFIG")
	return clientcmd.BuildConfigFromFlags("", kubeconfig)
}

func isArtifactoryImage(img string, artBase string) bool {
	return strings.HasPrefix(img, artBase+"/") || strings.HasPrefix(img, "https://"+artBase+"/") || strings.HasPrefix(img, "http://"+artBase+"/")
}

func imgRepoAndTag(image string) (repo string, tag string) {
	// expects <registry>/<path>:<tag> or <registry>/<path>@sha256:...
	if strings.Contains(image, "@") {
		parts := strings.Split(image, "@")
		return strings.TrimPrefix(parts[0], "/"), parts[1]
	}
	colon := strings.LastIndex(image, ":")
	if colon > -1 && colon > strings.LastIndex(image, "/") {
		return image[:colon], image[colon+1:]
	}
	return image, "latest"
}

func artManifestURL(artV2Base, repo, ref string) string {
	// repo must be without registry prefix; convert registry/path to path
	rp := repo
	if idx := strings.Index(repo, "/"); idx != -1 {
		rp = repo[idx+1:]
	}
	return fmt.Sprintf("%s/%s/manifests/%s", strings.TrimRight(artV2Base, "/"), rp, ref)
}

func checkArtifactoryExists(c Config, image string) (bool, error) {
	repo, ref := imgRepoAndTag(image)
	u := artManifestURL(c.ArtV2Base, repo, ref)
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("Accept", "application/vnd.oci.image.manifest.v1+json")
	if c.AuthHeader != "" {
		req.Header.Set("Authorization", c.AuthHeader)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil { return false, err }
	defer resp.Body.Close()
	if resp.StatusCode == 200 { return true, nil }
	if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404 {
		return false, nil
	}
	return false, fmt.Errorf("unexpected status %d", resp.StatusCode)
}

type rundeckRunResp struct {
	ID int `json:"id"`
}

func triggerRundeck(c Config, srcImage, destImage string) (int, error) {
	// POST {RUNDECK_URL}/api/{v}/job/{jobId}/run with Accept: application/json and options payload[6][12]
	apiVersion := "45" // set your server-supported version
	url := fmt.Sprintf("%s/api/%s/job/%s/run", strings.TrimRight(c.RundeckURL, "/"), apiVersion, c.RundeckJobID)
	payload := map[string]any{
		"options": map[string]string{
			"src_image": srcImage,
			"dest_image": destImage,
			"all": fmt.Sprintf("%v", c.MirrorAll),
		},
	}
	b, _ := json.Marshal(payload)
	req, _ := http.NewRequest("POST", url, strings.NewReader(string(b)))
	req.Header.Set("X-Rundeck-Auth-Token", c.RundeckAPIToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil { return 0, err }
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var r rundeckRunResp
		_ = json.NewDecoder(resp.Body).Decode(&r)
		return r.ID, nil
	}
	return 0, fmt.Errorf("rundeck run failed: %s", resp.Status)
}

func deriveDockerHubSource(artImage, artBase, dockerHubBase string) (string, error) {
	// artifactory.example.com/docker/org/image:tag -> docker.io/org/image:tag
	if !isArtifactoryImage(artImage, artBase) {
		return "", fmt.Errorf("not an artifactory image: %s", artImage)
	}
	withoutProto := artImage
	withoutProto = strings.TrimPrefix(withoutProto, "https://")
	withoutProto = strings.TrimPrefix(withoutProto, "http://")
	if !strings.HasPrefix(withoutProto, artBase+"/") {
		return "", fmt.Errorf("unexpected registry base in %s", artImage)
	}
	path := strings.TrimPrefix(withoutProto, artBase+"/")
	return dockerHubBase + "/" + path, nil
}

func emitEvent(rec record.EventRecorder, pod *corev1.Pod, typ, reason, msg string) {
	rec.Eventf(pod, typ, reason, msg)
}

func main() {
	cfg := loadConfig()
	restcfg, err := buildConfig()
	if err != nil { panic(err) }
	cs, err := kubernetes.NewForConfig(restcfg)
	if err != nil { panic(err) }

	// Events
	broadcaster := record.NewBroadcaster()
	defer broadcaster.Shutdown()
	eventRecorder := broadcaster.NewRecorder(cs.Scheme(), corev1.EventSource{Component: "image-mirror-controller"})
	broadcaster.StartRecordingToSink(&corev1.EventSinkImpl{Interface: cs.CoreV1().Events("")})

	// Pod informer across all namespaces
	watchlist := cache.NewListWatchFromClient(cs.CoreV1().RESTClient(), "pods", corev1.NamespaceAll, fields.Everything())
	_, controller := cache.NewInformer(
		watchlist,
		&corev1.Pod{},
		0,
		cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj interface{}) {
				pod := obj.(*corev1.Pod)
				go handlePod(cfg, cs, eventRecorder, pod)
			},
			UpdateFunc: func(oldObj, newObj interface{}) {
				pod := newObj.(*corev1.Pod)
				go handlePod(cfg, cs, eventRecorder, pod)
			},
		},
	)

	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200); w.Write([]byte("ok")) })
	go func() { _ = http.ListenAndServe(":8080", nil) }()

	stop := make(chan struct{})
	defer close(stop)
	go controller.Run(stop)
	select {}
}

var mirrorSem sync.Mutex
var activeMirrors = 0

func acquire(max int) bool {
	mirrorSem.Lock()
	defer mirrorSem.Unlock()
	if activeMirrors >= max { return false }
	activeMirrors++
	return true
}
func release() { mirrorSem.Lock(); activeMirrors--; mirrorSem.Unlock() }

func handlePod(cfg Config, cs *kubernetes.Clientset, rec record.EventRecorder, pod *corev1.Pod) {
	// Ignore succeeded/failed pods
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed { return }

	images := []string{}
	for _, c := range pod.Spec.InitContainers { images = append(images, c.Image) }
	for _, c := range pod.Spec.Containers { images = append(images, c.Image) }
	for _, c := range pod.Spec.EphemeralContainers { images = append(images, c.Image) }

	for _, img := range images {
		if !isArtifactoryImage(img, cfg.ArtBase) {
			// Only enforce Artifactory images; emit a warning
			emitEvent(rec, pod, corev1.EventTypeWarning, "ExternalRegistryImage", fmt.Sprintf("Image %s is not from %s; controller only checks Artifactory availability", img, cfg.ArtBase))
			continue
		}
		ok, err := checkArtifactoryExists(cfg, img)
		if err != nil {
			emitEvent(rec, pod, corev1.EventTypeWarning, "ArtifactoryCheckError", fmt.Sprintf("Error checking %s: %v", img, err))
			continue
		}
		if ok {
			continue
		}
		// missing → trigger mirror via Rundeck
		src, derr := deriveDockerHubSource(img, cfg.ArtBase, cfg.DockerHubBase)
		if derr != nil {
			emitEvent(rec, pod, corev1.EventTypeWarning, "DeriveSourceFailed", fmt.Sprintf("Cannot derive docker hub source for %s: %v", img, derr))
			continue
		}
		if !acquire(cfg.MaxConcurrent) {
			emitEvent(rec, pod, corev1.EventTypeNormal, "MirrorDeferred", fmt.Sprintf("Queue saturated, will retry mirroring %s later", img))
			continue
		}
		go func(p *corev1.Pod, dest, srcRef string) {
			defer release()
			emitEvent(rec, p, corev1.EventTypeNormal, "MirroringRequested", fmt.Sprintf("Triggering Rundeck to mirror %s -> %s", srcRef, dest))
			execID, terr := triggerRundeck(cfg, srcRef, dest)
			if terr != nil {
				emitEvent(rec, p, corev1.EventTypeWarning, "MirroringTriggerFailed", fmt.Sprintf("Rundeck trigger failed for %s: %v", dest, terr))
				return
			}
			emitEvent(rec, p, corev1.EventTypeNormal, "MirroringExecutionStarted", fmt.Sprintf("Rundeck execution %d for %s", execID, dest))

			// Poll Artifactory for availability
			ctx, cancel := context.WithTimeout(context.Background(), cfg.PollTimeout)
			defer cancel()
			t := time.NewTicker(cfg.PollInterval)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					emitEvent(rec, p, corev1.EventTypeWarning, "MirroringTimeout", fmt.Sprintf("Timed out waiting for %s", dest))
					return
				case <-t.C:
					ok, err := checkArtifactoryExists(cfg, dest)
					if err != nil {
						continue
					}
					if ok {
						emitEvent(rec, p, corev1.EventTypeNormal, "MirroringCompleted", fmt.Sprintf("Image available: %s", dest))
						return
					}
				}
			}
		}(pod.DeepCopy(), img, src)
	}
}
