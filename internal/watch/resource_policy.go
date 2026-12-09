// SPDX-License-Identifier: Apache-2.0

package watch

const defaultResourceExclusionReason = "excluded by GitOps Reverser default watch policy"

func allowedResource(group, resource string) (bool, string) {
	if isDefaultResourceExcluded(group, resource) {
		return false, defaultResourceExclusionReason
	}
	return true, ""
}

func isDefaultResourceExcluded(group, resource string) bool {
	switch groupResourceKey(group, resource) {
	case groupResourceKey("", "pods"),
		groupResourceKey("", "events"),
		groupResourceKey("events.k8s.io", "events"),
		groupResourceKey("", "endpoints"),
		groupResourceKey("discovery.k8s.io", "endpointslices"),
		groupResourceKey("coordination.k8s.io", "leases"),
		groupResourceKey("apps", "controllerrevisions"),
		groupResourceKey("flowcontrol.apiserver.k8s.io", "flowschemas"),
		groupResourceKey("flowcontrol.apiserver.k8s.io", "prioritylevelconfigurations"),
		groupResourceKey("batch", "jobs"),
		groupResourceKey("batch", "cronjobs"),
		// A save is a request to GitOps Reverser, never state to mirror. A CommitRequest may sit in a
		// namespace a WatchRule mirrors, on a source cluster as on the control cluster.
		groupResourceKey("configbutler.ai", "commitrequests"),
		// A CommitWindow is GitOps Reverser's record of a window. Mirrored, each record would commit,
		// and the commit would open a window of its own.
		groupResourceKey("configbutler.ai", "commitwindows"):
		return true
	default:
		return false
	}
}

// ResourceNotMirrored reports a resource the operator's watch policy never mirrors, and why: a kind
// a rule names that the operator leaves alone whatever the rule says.
func ResourceNotMirrored(group, resource string) (bool, string) {
	allowed, reason := allowedResource(group, resource)
	return !allowed, reason
}
