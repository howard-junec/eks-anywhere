package e2e

import (
	"archive/tar"
	"bytes"
	"crypto/x509"
	"encoding/csv"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go/aws"
	awss3 "github.com/aws/aws-sdk-go/service/s3"
	"github.com/aws/eks-anywhere/internal/pkg/api"
	"github.com/aws/eks-anywhere/internal/pkg/ssm"
	"github.com/go-logr/logr"
	"github.com/gocarina/gocsv"
)

const smokeTestName = "TestTinkerbellKubernetes137UbuntuSnponlyRegistryMirror"
const smokeRunnerDirectory = "/home/e2e/.physical-smoke"

// The inventory can include a vendor column that is not part of hardware.Machine.
// Retain only allowlisted vendor labels in process memory while the scheduler allocates the node.
var smokeInventoryVendors sync.Map

func rememberSmokeVendors(data []byte) error {
	r := csv.NewReader(bytes.NewReader(data))
	headers, err := r.Read()
	if err != nil {
		return fmt.Errorf("invalid inventory header")
	}
	mac, vendor := -1, -1
	for i, h := range headers {
		switch strings.ToLower(strings.TrimSpace(h)) {
		case "mac":
			mac = i
		case "vendor":
			vendor = i
		}
	}
	if mac < 0 {
		return fmt.Errorf("inventory lacks MAC column")
	}
	if vendor < 0 {
		return nil
	}
	for {
		row, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("invalid inventory row")
		}
		v := strings.ToLower(strings.TrimSpace(row[vendor]))
		switch v {
		case "hewlett-packard", "hpe":
			v = "hp"
		case "super micro computer", "super micro":
			v = "supermicro"
		}
		switch v {
		case "dell", "hp", "supermicro":
			smokeInventoryVendors.Store(strings.ToLower(strings.TrimSpace(row[mac])), v)
		}
	}
	return nil
}

// Leave the reservation and cleanup to the ordinary scheduler and limit only its eligible pool.
func selectSmokeVendor(pool []*api.Hardware, selection string) ([]*api.Hardware, error) {
	if selection == "" {
		return pool, nil
	}
	if selection != "dell" && selection != "hp" {
		return nil, fmt.Errorf("vendor selection must be dell or hp")
	}
	var eligible []*api.Hardware
	for _, h := range pool {
		v, ok := smokeInventoryVendors.Load(strings.ToLower(strings.TrimSpace(h.MACAddress)))
		if ok && v == selection {
			eligible = append(eligible, h)
		}
	}
	if len(eligible) == 0 {
		return nil, fmt.Errorf("no matching CI hardware for selected vendor %s", selection)
	}
	return eligible, nil
}

func (e *E2ESession) runSmokeTest() (result *testCommandResult, err error) {
	if len(e.hardware) != 1 {
		return nil, fmt.Errorf("the smoke test requires exactly one scheduled machine")
	}
	const dir = smokeRunnerDirectory
	const createCertificate = `set -eu; umask 077; mkdir -m 700 ` + dir + `; openssl req -x509 -newkey rsa:3072 -nodes -days 1 -subj /CN=physical-smoke-runner -keyout ` + dir + `/key -out ` + dir + `/cert >/dev/null 2>&1; cat ` + dir + `/cert`
	out, err := ssm.RunCommand(e.session, logr.Discard(), e.instanceId, createCertificate, ssmTimeout)
	if err != nil {
		return nil, err
	}
	if !out.Successful() {
		return nil, fmt.Errorf("could not create the runner certificate")
	}
	defer func() {
		cleanErr := ssm.Run(e.session, logr.Discard(), e.instanceId, "rm -rf -- "+dir, ssmTimeout)
		if err == nil && cleanErr != nil {
			err = fmt.Errorf("removing the private runner directory failed")
		}
	}()
	ciphertext, err := e.encryptSmokeInput(out.StdOut)
	if err != nil {
		return nil, err
	}
	key := e.jobId + "/physical-smoke/input.cms"
	resource := "s3://" + e.storageBucket + "/" + key
	if !regexp.MustCompile(`^s3://[a-zA-Z0-9._:/-]+$`).MatchString(resource) {
		return nil, fmt.Errorf("unexpected smoke test S3 location")
	}
	service := awss3.New(e.session)
	_, err = service.PutObject(&awss3.PutObjectInput{Bucket: aws.String(e.storageBucket), Key: aws.String(key), Body: bytes.NewReader(ciphertext), ServerSideEncryption: aws.String("AES256")})
	if err != nil {
		return nil, fmt.Errorf("sending ciphertext to the job storage bucket: %w", err)
	}
	defer func() {
		_, cleanErr := service.DeleteObject(&awss3.DeleteObjectInput{Bucket: aws.String(e.storageBucket), Key: aws.String(key)})
		if cleanErr != nil && err == nil {
			err = fmt.Errorf("removing encrypted smoke input from job storage: %w", cleanErr)
		}
	}()
	// Only the disposable admin runner holds the decryption key. No SSM command or
	// published file contains credentials, node addresses, or raw test output.
	script := `set -eu
set +x
umask 077
dir=` + dir + `
finish() {
 result=$?
 trap - EXIT
 set +e
vendor=unknown
case "${SGX_TEST_VENDOR:-}" in dell|hp|supermicro) vendor="$SGX_TEST_VENDOR";; esac
stage=setup
if [ -f "$dir/stage" ]; then read -r stage < "$dir/stage" || true; fi
case "$stage" in reserved|input-ready|cli-verified|bundle-verified|create-started|create-registry-tls|create-image-fetch|create-preflight|create-provisioning-timeout|create-unclassified|created|bootstrap-verified|node-ready|helm-verified|passed) ;; *) stage=setup;; esac
if [ "$result" -eq 0 ] && [ "$stage" = passed ]; then
 failure=0; detail=''
else
 failure=1; result=1; detail="<failure message=\"stage $stage\"/>"
fi
printf '<testsuites tests="1" failures="%s" skipped="0"><testsuite name="physical" tests="1" failures="%s" skipped="0"><testcase classname="tinkerbell.%s" name="` + smokeTestName + `">%s</testcase></testsuite></testsuites>\n' "$failure" "$failure" "$vendor" "$detail" > /home/e2e/junit-testing.xml
rm -rf -- "$dir"
 exit "$result"
}
trap finish EXIT
printf '%s\n' reserved > "$dir/stage"
aws s3 cp --only-show-errors '` + resource + `' "$dir/input.cms"
openssl cms -decrypt -binary -inform DER -recip "$dir/cert" -inkey "$dir/key" -in "$dir/input.cms" -out "$dir/input.tar"
tar -xf "$dir/input.tar" -C "$dir"
rm -f "$dir/key" "$dir/cert" "$dir/input.cms" "$dir/input.tar"
. "$dir/environment"
printf '%s\n' input-ready > "$dir/stage"
rm -f "$dir/environment"
mkdir -m 700 "$dir/work"
cd "$dir/work"
ln -s /home/e2e/bin bin
export PATH="/home/e2e/bin:$PATH"
export DOCKER_CONFIG="$dir/docker-config"
mkdir -m 700 "$DOCKER_CONFIG"
chmod 0755 /home/e2e/bin/eksctl-anywhere /home/e2e/bin/e2e.test
printf '%s  %s\n' "$SGX_EXPECTED_CLI_SHA256" /home/e2e/bin/eksctl-anywhere | sha256sum -c - >/dev/null
printf '%s\n' cli-verified > "$dir/stage"
if [ -z "${T_TINKERBELL_BOOTSTRAP_IP:-}" ]; then T_TINKERBELL_BOOTSTRAP_IP=$(sed -n 's/^T_TINKERBELL_BOOTSTRAP_IP=//p' /etc/environment | tail -n1); export T_TINKERBELL_BOOTSTRAP_IP;fi
test -n "$T_TINKERBELL_BOOTSTRAP_IP"
test "$(./bin/e2e.test -test.list '^` + smokeTestName + `$')" = '` + smokeTestName + `'
result=0
./bin/e2e.test -test.run '^` + smokeTestName + `$' -test.timeout 150m > /dev/null 2>&1 || result=$?
exit "$result"`
	return ssm.RunCommand(e.session, logr.Discard(), e.instanceId, script, e2eTimeout+e2eSSMTimeoutPadding)
}

func (e *E2ESession) encryptSmokeInput(publicPEM []byte) ([]byte, error) {
	block, _ := pem.Decode(publicPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("runner certificate missing")
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return nil, fmt.Errorf("invalid runner certificate")
	}
	file, err := os.CreateTemp("", "smoke-runner-cert-*.pem")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	if err = pem.Encode(file, block); err != nil {
		file.Close()
		return nil, err
	}
	if err = file.Close(); err != nil {
		return nil, err
	}
	var hardware bytes.Buffer
	if err = gocsv.Marshal(&e.hardware, &hardware); err != nil {
		return nil, fmt.Errorf("encoding reserved test hardware failed")
	}
	e.testEnvVars[tinkerbellInventoryCsvFilePathEnvVar] = smokeRunnerDirectory + "/hardware.csv"
	e.testEnvVars["SGX_TEST_VENDOR"] = "unknown"
	if v, ok := smokeInventoryVendors.Load(strings.ToLower(e.hardware[0].MACAddress)); ok {
		e.testEnvVars["SGX_TEST_VENDOR"] = v.(string)
	}
	e.testEnvVars["SGX_TEST_STAGE"] = smokeRunnerDirectory + "/stage"
	var env strings.Builder
	valid := regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*$`)
	for name, value := range e.testEnvVars {
		if !valid.MatchString(name) {
			return nil, fmt.Errorf("invalid test variable name")
		}
		fmt.Fprintf(&env, "export %s='%s'\n", name, strings.ReplaceAll(value, "'", "'\\''"))
	}
	var plain bytes.Buffer
	w := tar.NewWriter(&plain)
	for name, data := range map[string][]byte{"environment": []byte(env.String()), "hardware.csv": hardware.Bytes()} {
		if err = w.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data))}); err != nil {
			return nil, err
		}
		if _, err = w.Write(data); err != nil {
			return nil, err
		}
	}
	if err = w.Close(); err != nil {
		return nil, err
	}
	cmd := exec.Command("openssl", "cms", "-encrypt", "-binary", "-aes256", "-outform", "DER", file.Name())
	cmd.Stdin = &plain
	cipher, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("encrypting private test input for this runner failed")
	}
	return cipher, nil
}

func smokeHardwarePool(data []byte) ([]*api.Hardware, error) {
	if err := rememberSmokeVendors(data); err != nil {
		return nil, err
	}
	h, err := api.NewHardwareSlice(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("could not read test hardware")
	}
	return h, nil
}
