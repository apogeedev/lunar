package connmgr

import "github.com/apogeedev/lunar/internal/remote/deploy"

// PerProfile makes a Config.Connectors that gives each profile installation
// its own Deployer, so that no SSH client or relay state is shared between
// profiles.
func PerProfile(newDeployer func(installation string) *deploy.Deployer) func(string) Connector {
	return func(installation string) Connector { return Deploy(newDeployer(installation)) }
}
