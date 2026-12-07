// Port of mj-setup/src/doctor/sshd.rs.

// Effective host SSH limits; inspection never changes the host.

package setup

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func checks(config configStatus, executor core.CommandExecutor) []DoctorCheck {
	panic("unported: mj-setup/src/doctor/sshd.rs checks")
}

func check(id string, ssh *core.SshTarget, executor core.CommandExecutor) DoctorCheck {
	panic("unported: mj-setup/src/doctor/sshd.rs check")
}
