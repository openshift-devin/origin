package apiserver

import (
	"context"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
	"k8s.io/kubernetes/test/e2e/framework"
	admissionapi "k8s.io/pod-security-admission/api"

	configv1 "github.com/openshift/api/config/v1"

	exutil "github.com/openshift/origin/test/extended/util"
)

var kcLocations = map[string]string{
	"localhost.kubeconfig":          "/etc/kubernetes/static-pod-resources/kube-apiserver-certs/secrets/node-kubeconfigs/localhost.kubeconfig",
	"lb-ext.kubeconfig":             "/etc/kubernetes/static-pod-resources/kube-apiserver-certs/secrets/node-kubeconfigs/lb-ext.kubeconfig",
	"lb-int.kubeconfig":             "/etc/kubernetes/static-pod-resources/kube-apiserver-certs/secrets/node-kubeconfigs/lb-int.kubeconfig",
	"localhost-recovery.kubeconfig": "/etc/kubernetes/static-pod-resources/kube-apiserver-certs/secrets/node-kubeconfigs/localhost-recovery.kubeconfig",
}
var kubeApiserverLocations = map[string]string{
	"check-endpoints.kubeconfig":    "/etc/kubernetes/static-pod-certs/configmaps/check-endpoints-kubeconfig/kubeconfig",
	"control-plane-node.kubeconfig": "/etc/kubernetes/static-pod-certs/configmaps/control-plane-node-kubeconfig/kubeconfig",
}

var _ = g.Describe("[Conformance][sig-api-machinery][Feature:APIServer] local kubeconfig", func() {
	defer g.GinkgoRecover()
	oc := exutil.NewCLIWithPodSecurityLevel("apiserver", admissionapi.LevelPrivileged)

	for kubeconfig := range kcLocations {
		g.It(fmt.Sprintf("%q should be present on all masters and work", kubeconfig), func() {
			testKubeConfig(oc, kubeconfig, testNode)
		})
	}

	for kubeconfig := range kubeApiserverLocations {
		g.It(fmt.Sprintf("%q should be present in all kube-apiserver containers", kubeconfig), func() {
			// skip on microshift
			isMicroShift, err := exutil.IsMicroShiftCluster(oc.AdminKubeClient())
			o.Expect(err).NotTo(o.HaveOccurred())
			if isMicroShift {
				g.Skip("Not supported on Microshift")
			}
			testKubeConfig(oc, kubeconfig, testKubeApiserverContainer)
		})
	}
})

func testKubeConfig(oc *exutil.CLI, kubeconfig string, testFn func(oc *exutil.CLI, kubeconfig, masterName string) error) {
	// external controlplane topology doesn't have master nodes
	controlPlaneTopology, err := exutil.GetControlPlaneTopology(oc)
	o.Expect(err).NotTo(o.HaveOccurred())
	if *controlPlaneTopology == configv1.ExternalTopologyMode {
		g.Skip("ExternalControlPlaneTopology doesn't have master node kubeconfigs")
	}

	masterNodes, err := oc.AdminKubeClient().CoreV1().Nodes().List(context.Background(), metav1.ListOptions{
		LabelSelector: `node-role.kubernetes.io/master`,
	})
	o.Expect(err).NotTo(o.HaveOccurred())
	framework.Logf("Discovered %d master nodes.", len(masterNodes.Items))
	o.Expect(masterNodes.Items).NotTo(o.HaveLen(0))
	for _, master := range masterNodes.Items {
		err := retry.OnError(
			wait.Backoff{
				Duration: 2 * time.Second,
				Steps:    3,
				Factor:   5.0,
				Jitter:   0.1,
			},
			func(err error) bool {
				// retry error when kube-apiserver was temporarily unavailable, this matches oc error coming from:
				// https://github.com/kubernetes/kubernetes/blob/cbb5ea8210596ada1efce7e7a271ca4217ae598e/staging/src/k8s.io/kubectl/pkg/cmd/util/helpers.go#L237-L243
				matched, _ := regexp.MatchString("The connection to the server .+ was refused - did you specify the right host or port", err.Error())
				return !matched
			},
			func() error {
				return testFn(oc, kubeconfig, master.Name)
			})
		o.Expect(err).NotTo(o.HaveOccurred())
	}
}

func testNode(oc *exutil.CLI, kubeconfig, masterName string) error {
	g.By("Testing master node " + masterName)
	kubeconfigPath, ok := kcLocations[kubeconfig]
	if !ok {
		return fmt.Errorf("location for %s kubeconfig not found", kubeconfig)
	}
	framework.Logf("Verifying kubeconfig %q on master %q", kubeconfig, masterName)
	out, err := oc.AsAdmin().Run("debug").Args("node/"+masterName, "--", "chroot", "/host", "/bin/bash", "-euxo", "pipefail", "-c",
		fmt.Sprintf(`oc --kubeconfig "%s" get namespace kube-system`, kubeconfigPath)).Output()
	framework.Logf("%s", out)
	if err != nil {
		return fmt.Errorf("%s", out)
	}
	return nil
}

func testKubeApiserverContainer(oc *exutil.CLI, kubeconfig, masterName string) error {
	g.By("Testing kube-apiserver container on master node " + masterName)
	kubeconfigPath, ok := kubeApiserverLocations[kubeconfig]
	if !ok {
		return fmt.Errorf("location for %s kubeconfig not found", kubeconfig)
	}

	// Read and parse the kubeconfig from the container. Previously this test
	// copied the host oc binary into the container via "oc cp", but on RHCOS 10
	// the host oc binary is linked against glibc 2.38+ which is not available
	// in the kube-apiserver container, causing:
	//   /tmp/oc: /lib64/libc.so.6: version `GLIBC_2.38' not found
	// Instead, we validate the kubeconfig with client-go and verify API
	// connectivity using curl from inside the container.
	framework.Logf("Reading kubeconfig %q from kube-apiserver container in master %q", kubeconfig, masterName)
	out, err := oc.AsAdmin().Run("exec").Args("-n", "openshift-kube-apiserver", "kube-apiserver-"+masterName, "--", "cat", kubeconfigPath).Output()
	if err != nil {
		return fmt.Errorf("failed to read kubeconfig %s: %s", kubeconfigPath, out)
	}

	config, err := clientcmd.Load([]byte(out))
	if err != nil {
		return fmt.Errorf("failed to parse kubeconfig %s: %v", kubeconfigPath, err)
	}

	if err := clientcmd.Validate(*config); err != nil {
		return fmt.Errorf("kubeconfig %s is invalid: %v", kubeconfigPath, err)
	}

	contextName := config.CurrentContext
	if contextName == "" {
		for name := range config.Contexts {
			contextName = name
			break
		}
	}
	if contextName == "" {
		return fmt.Errorf("kubeconfig %s has no contexts defined", kubeconfigPath)
	}

	ctx := config.Contexts[contextName]
	if ctx == nil {
		return fmt.Errorf("kubeconfig %s: context %q not found", kubeconfigPath, contextName)
	}
	cluster := config.Clusters[ctx.Cluster]
	if cluster == nil || cluster.Server == "" {
		return fmt.Errorf("kubeconfig %s: cluster %q not found or has no server URL", kubeconfigPath, ctx.Cluster)
	}

	// Build a shell script that uses curl to verify API connectivity from inside
	// the container. Handles both file-referenced and embedded certificate data.
	var scriptParts []string
	scriptParts = append(scriptParts, "set -euo pipefail")

	curlArgs := "-s -o /dev/null -w '%{http_code}'"

	if cluster.CertificateAuthority != "" {
		curlArgs += fmt.Sprintf(" --cacert '%s'", cluster.CertificateAuthority)
	} else if len(cluster.CertificateAuthorityData) > 0 {
		scriptParts = append(scriptParts,
			fmt.Sprintf("echo '%s' | base64 -d > /tmp/verify-ca.crt",
				base64.StdEncoding.EncodeToString(cluster.CertificateAuthorityData)))
		curlArgs += " --cacert /tmp/verify-ca.crt"
	} else {
		curlArgs += " -k"
	}

	authInfo := config.AuthInfos[ctx.AuthInfo]
	if authInfo != nil {
		if authInfo.ClientCertificate != "" {
			curlArgs += fmt.Sprintf(" --cert '%s'", authInfo.ClientCertificate)
		} else if len(authInfo.ClientCertificateData) > 0 {
			scriptParts = append(scriptParts,
				fmt.Sprintf("echo '%s' | base64 -d > /tmp/verify-client.crt",
					base64.StdEncoding.EncodeToString(authInfo.ClientCertificateData)))
			curlArgs += " --cert /tmp/verify-client.crt"
		}

		if authInfo.ClientKey != "" {
			curlArgs += fmt.Sprintf(" --key '%s'", authInfo.ClientKey)
		} else if len(authInfo.ClientKeyData) > 0 {
			scriptParts = append(scriptParts,
				fmt.Sprintf("echo '%s' | base64 -d > /tmp/verify-client.key",
					base64.StdEncoding.EncodeToString(authInfo.ClientKeyData)))
			curlArgs += " --key /tmp/verify-client.key"
		}
	}

	curlArgs += fmt.Sprintf(" '%s/api'", cluster.Server)
	scriptParts = append(scriptParts, fmt.Sprintf("curl %s", curlArgs))

	verifyScript := strings.Join(scriptParts, "\n")

	framework.Logf("Verifying kubeconfig %q in kube-apiserver container in master %q using curl", kubeconfig, masterName)
	out, err = oc.AsAdmin().Run("exec").Args("-n", "openshift-kube-apiserver", "kube-apiserver-"+masterName, "--",
		"/bin/bash", "-c", verifyScript).Output()
	framework.Logf("curl response code: %s", out)
	if err != nil {
		return fmt.Errorf("kubeconfig %s verification failed: %v (output: %s)", kubeconfigPath, err, out)
	}

	return nil
}
