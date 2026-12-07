// Port of mj-setup/src/lib.rs.

// What Mjolnir finds on a machine and what it can say is wrong with it:
// first-run discovery of harnesses, logins, container engines and the
// current project (`setup`), and the doctor's checks over a configured
// installation (`doctor`).
//
// It sits above `mj-controller`, which it inspects and which does not use
// it, so an edit here rebuilds neither the controller nor its tests.

package setup
