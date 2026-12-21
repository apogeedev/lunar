// Package connmgr keeps Lunar's SSH connections to machines: one per profile
// installation and machine record, shared by every directory on that machine,
// and never shared between profiles.
//
// It decides when to connect, not how: a Connector does that (see Deploy for
// package deploy). Nothing connects because Lunar started or because a machine
// is saved. A connection is made for
//
//   - a run that is live or unresolved, or termination work outstanding, as the
//     Inventory says: at Start, when the inventory changes (Reconcile), after a
//     failure every RetryInterval, and at once on Wake;
//   - a user action: Acquire for a selection, onboarding or a read-only file
//     request, and Refresh, which also bypasses any retry delay.
//
// Reading Snapshots never touches the network. Checks of one machine are
// coalesced, checks of different machines share a bounded number of slots, and
// a connection nobody needs is closed after IdleTimeout. Closing a connection
// ends only Lunar's side: agents keep running in the relay on the machine.
//
// Orphan cleanup is scheduled on its own, every CleanupInterval, and only for
// machines the inventory reports orphans on.
package connmgr
