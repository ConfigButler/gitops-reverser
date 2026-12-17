// SPDX-License-Identifier: Apache-2.0

package applier

import (
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// Which objects of a failed apply the API server refused, read from what the applier says of it. The branch worker needs
// it for one thing: an object that holds an edit and a push together goes back to the version in the cluster when the two
// do not fit (internal/git/merged_objects.go). So an object is named only for a write of its own that was refused. An
// API server that did not answer refused nothing, and neither did an object whose health check failed: it was written.

// refusedWrite is how Flux and folder-apply begin the error of a write that failed: the object, "dry-run failed" or
// "apply failed", and for Flux the API server's reason in parentheses.
var refusedWrite = regexp.MustCompile(
	`(?:^|[\s;,\[])([A-Za-z0-9][\w.\-]*(?:/[\w.:\-]*)+) (?:dry-run|dry run|apply) failed(?: \((\w+)\))?: ([^\n]*)`,
)

// refusedAWrite reports whether an error is an API server refusing an object, given the reason beside it, empty when the
// applier names none. An API server that gave no answer, or failed on its own side, says nothing about the object: the
// same write may succeed the next time.
func refusedAWrite(reason, message string) bool {
	says := func(text string) bool { return strings.Contains(message, text) }
	switch {
	case slices.ContainsFunc([]string{" is invalid: ", "denied the request", "denied request", " is forbidden: "}, says):
		return true
	case slices.Contains([]string{
		"Timeout", "ServerTimeout", "ServiceUnavailable", "TooManyRequests", "InternalError", "Unauthorized", "Conflict",
	}, reason):
		return false
	}
	return !slices.ContainsFunc([]string{
		"dial tcp",
		"connection re",
		"EOF",
		"i/o timeout",
		"TLS handshake",
		"no such host",
		"http2: ",
		"context deadline",
		"context canceled",
		"timed out",
		"imeout: ",
		"oo many requests",
		"currently unable to handle",
		"etcdserver",
		"nternal error occurred",
		"failed calling webhook",
		"nauthorized",
		"object has been modified",
	}, says)
}

// namespacedNameSteps is what the namespace and the name take of an object's path.
const namespacedNameSteps = 2

// maxRefusedReasonBytes bounds what is kept of why an object was refused: it is for a log line.
const maxRefusedReasonBytes = 1 << 10

func refusedIn(message string, object func(path []string) (git.RefusedObject, bool)) []git.RefusedObject {
	var refused []git.RefusedObject
	for _, found := range refusedWrite.FindAllStringSubmatch(message, -1) {
		if !refusedAWrite(found[2], found[3]) {
			continue
		}
		if o, ok := object(strings.Split(found[1], "/")); ok {
			o.Reason = found[3]
			if len(o.Reason) > maxRefusedReasonBytes {
				o.Reason = strings.ToValidUTF8(o.Reason[:maxRefusedReasonBytes], "") + " ..."
			}
			refused = append(refused, o)
		}
	}
	return refused
}

// refusedByFlux reads the Ready message of a Kustomization, which names an object as Kind/namespace/name, or Kind/name
// for a cluster-scoped one.
func refusedByFlux(message string) []git.RefusedObject {
	return refusedIn(message, func(path []string) (git.RefusedObject, bool) {
		o := git.RefusedObject{Kind: path[0], Name: path[len(path)-1], GroupUnknown: true}
		if len(path) == 1+namespacedNameSteps {
			o.Namespace = path[1]
		}
		return o, len(path) <= 1+namespacedNameSteps
	})
}

// refusedByFolderApply reads the reason of a run, which names an object as apiVersion/Kind/namespace/name, with nothing
// for the namespace of a cluster-scoped one.
func refusedByFolderApply(reason string) []git.RefusedObject {
	return refusedIn(reason, func(path []string) (git.RefusedObject, bool) {
		// The apiVersion is one step for the core group and two for any other.
		group := ""
		if path[0] != "v1" {
			group, path = path[0], path[1:]
		}
		if len(path) != 1+1+namespacedNameSteps {
			return git.RefusedObject{}, false
		}
		return git.RefusedObject{Group: group, Kind: path[1], Namespace: path[2], Name: path[3]}, true
	})
}

// argoSyncFailed is the status of a resource Argo CD could not write.
const argoSyncFailed = "SyncFailed"

// refusedByArgoCD reads the result of each resource in an Application's operation state.
func refusedByArgoCD(operationState map[string]any) []git.RefusedObject {
	results, _, _ := unstructured.NestedSlice(operationState, "syncResult", "resources")
	var refused []git.RefusedObject
	for _, entry := range results {
		result, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		field := func(name string) string {
			value, _ := result[name].(string)
			return value
		}
		// A hook runs beside the folder's objects; what it says is not about one of them.
		if field("status") != argoSyncFailed || field("hookType") != "" || !refusedAWrite("", field("message")) {
			continue
		}
		refused = append(refused, git.RefusedObject{
			Group: field(
				"group",
			),
			Kind:      field("kind"),
			Namespace: field("namespace"),
			Name:      field("name"),
			Reason:    field("message"),
		})
	}
	return refused
}
