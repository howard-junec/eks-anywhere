package e2e

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"

	"github.com/go-logr/logr"

	"github.com/aws/eks-anywhere/internal/pkg/ssm"
	e2etests "github.com/aws/eks-anywhere/test/framework"
)

const sshPrivateKeyVar = "T_SSH_PRIVATE_KEY"

func isBottlerocketKMSUpgrade(testRegex string) bool {
	switch strings.Trim(testRegex, "^$") {
	case "TestVSphereKubernetes135To136BottlerocketKMSIRSAEtcdEncryptionUpgrade",
		"TestVSphereKubernetes135To136BottlerocketKMSIRSAStalledJoinRecovery":
		return true
	default:
		return false
	}
}

func (e *E2ESession) setupEtcdEncryption(testRegex string) error {
	if !strings.Contains(testRegex, "EtcdEncryption") && !isBottlerocketKMSUpgrade(testRegex) {
		return nil
	}

	for _, eVar := range append(e2etests.RequiredEtcdEncryptionEnvVars(), "T_KMS_KEY_REGION", "T_KMS_UPGRADE_BUNDLE") {
		if val, ok := os.LookupEnv(eVar); ok {
			e.testEnvVars[eVar] = val
		}
	}

	sshPrivateKey, ok := os.LookupEnv(sshPrivateKeyVar)
	if !ok {
		return fmt.Errorf("required env var %s is not set", sshPrivateKey)
	}

	decodedKey, err := base64.StdEncoding.DecodeString(sshPrivateKey)
	if err != nil {
		return fmt.Errorf("decoding ssh key: %v", err)
	}

	command := fmt.Sprintf("sudo cat <<EOF>> %s\n%s\nEOF", e2etests.SSHKeyPath, string(decodedKey))
	if err := ssm.Run(e.session, logr.Discard(), e.instanceId, command, ssmTimeout); err != nil {
		return fmt.Errorf("mounting ssh key in instance: %v", err)
	}

	command = fmt.Sprintf("sudo chmod 600 %s", e2etests.SSHKeyPath)
	if err := ssm.Run(e.session, logr.Discard(), e.instanceId, command, ssmTimeout); err != nil {
		return fmt.Errorf("setting permissions on ssh key: %v", err)
	}

	return nil
}
