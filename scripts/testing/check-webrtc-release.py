#!/usr/bin/env python3
"""Fail a release when qualification evidence contains skips or lacks gates."""
import json
import pathlib
import sys

REQUIRED = {
    "core": {
        'TestMediaSnapshotsDecisionsAndAutomaticTranscriptionRealE2E',
        'TestRTCAdaptiveForwardingAndHarnessRealE2E',
        'TestRTCAdmissionSignalingAndRevocationRealE2E',
        'TestRTCApplicationDataFilesAndHarnessRealE2E',
        'TestRTCBackendNodeConfigurationAndHarnessRealE2E',
        'TestRTCByteCeilingQualificationRealE2E',
        'TestRTCClusterOwnershipFailoverAndHarnessRealE2E',
        'TestRTCConcurrentCloseQualificationRealE2E',
        'TestRTCConfigurationApplicationStatusRealE2E',
        'TestRTCDirectConsentFileHarnessAndMeteringRealE2E',
        'TestRTCFirstCallAndProvisioningRealE2E',
        'TestRTCGraphQLAndScheduledControlsRealE2E',
        'TestRTCLocalDrainRebindAndHarnessRealE2E',
        'TestRTCNativeTURNClusterFailuresAndHarnessRealE2E',
        'TestRTCAnswerAppliedCompatibilityRealE2E',
        'TestRTCCollaborationRealE2E',
        'TestRTCMediaIntelligenceRealE2E',
        'TestRTCMeetingAndWebinarRecipesRealE2E',
        'TestRTCVisualInspectionAndControlRealE2E',
        'TestRTCNativeTURNBackendConfigurationRealE2E',
        'TestRTCPhase7OwnerRoutingAndHarnessRealE2E',
        'TestRTCPostgresBootstrapRestartRealE2E',
        'TestRTCQualityRecoveryAfterLocalLimitingRealE2E',
        'TestRTCQuotaQualificationRealE2E',
        'TestRTCRecordingWHIPWHEPAndHarnessRealE2E',
        'TestRTCStreamsSFUCaptionsAndHarnessRealE2E',
        'TestRTCSwitchUserPreservesRoomAndMeteringAuthorityRealE2E',
        'TestRTCTransportQualificationRealE2E',
        'TestRTPCameraSourceSnapshotTranscriptionAndHarnessRealE2E',
    },
    "browser": {"TestRTCBrowserNetworkAndNativeTURNRealE2E"},
    "load": {"TestRTCCapacityAndSoakRealE2E"},
}

def verify(root):
    summary = {}
    for gate, required in REQUIRED.items():
        passed = set()
        package_passed = False
        with (pathlib.Path(root) / (gate + ".jsonl")).open() as source:
            for line in source:
                event = json.loads(line)
                action = event.get("Action")
                if action in ("skip", "fail"):
                    raise ValueError(f"{gate}: {action}: {event.get('Test', event.get('Package'))}")
                if action == "pass":
                    if event.get("Test"):
                        passed.add(event["Test"])
                    else:
                        package_passed = True
        if not package_passed or not required <= passed:
            raise ValueError(f"{gate}: missing passing evidence: {sorted(required - passed)}")
        summary[gate] = sorted(passed)
    return summary

if __name__ == "__main__":
    print(json.dumps(verify(sys.argv[1]), indent=2))
