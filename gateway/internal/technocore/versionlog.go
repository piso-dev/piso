package technocore

import "log"

// logVersion records a content_version transition with the decision that
// produced it. Every version change on a gateway goes through here, so a bump
// can always be traced to a branch. old and new are equal when a branch
// deliberately keeps the version.
func logVersion(reason, resourceID, name string, old, new int, fields string) {
	if fields != "" {
		fields = " " + fields
	}
	log.Printf("technocore: version resource=%s name=%q old=%d new=%d reason=%s%s", resourceID, name, old, new, reason, fields)
}

// logPublish records why a local row is about to be sent to the coordinator,
// and the base version it is sent against. The coordinator answers with the new
// version, which stampAfterShare logs as publish_accepted.
func logPublish(resourceID, name, method string, base int, reason string) {
	log.Printf("technocore: version publish resource=%s name=%q method=%s base=%d reason=%s", resourceID, name, method, base, reason)
}
