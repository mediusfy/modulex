# Technical debt

## services/prreview/worker/worker.go — comment delivery across lease changes

GitHub writes and job-store transactions cannot commit atomically. The worker limits writes to the lease deadline, retains a newly created ID during a transient store outage and checks delivery before metering. A crash before persistence or a server accepting an edit after client cancellation can still leave an orphan or a stale note. A future reconciler should identify App-owned comments with a stable PR marker and restore the latest confirmed result after a takeover.
