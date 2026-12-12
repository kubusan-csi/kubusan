// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	csiclient "kubusan.io/kubusan/internal/csi/common/client"
)

// terminalFailureStatus converts the terminal-failure verdict a wait
// surfaced as a *csiclient.TerminalConditionError into the CSI status
// the sidecar must see (issue #316, assessment KSA-17):
// FailedPrecondition carrying the manager's own message, so
// "volume group missing" fails CreateVolume/CreateSnapshot
// immediately and explained instead of suffocating in a timeout.
//
// FailedPrecondition is the CSI code for "the system is not in a
// state to execute this call" - the external-provisioner surfaces it
// on the PVC as a warning event, and its retries stay cheap because
// the RPC returns at once.  Any other error passes through unchanged.
func terminalFailureStatus(err error) error {
	var terminal *csiclient.TerminalConditionError
	if errors.As(err, &terminal) {
		return status.Error(codes.FailedPrecondition, terminal.Error())
	}
	return err
}
