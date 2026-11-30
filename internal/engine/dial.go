package engine

import (
	"github.com/jancernik/deeplo/internal/bootstrap"
	"github.com/jancernik/deeplo/internal/config"
	"github.com/jancernik/deeplo/internal/ssh"
)

// Returns the SSH settings for reaching host with the daemon's key and known_hosts.
func HostDialConfig(env *bootstrap.Config, host config.Host) ssh.DialConfig {
	return ssh.DialConfig{
		Address:        host.Address,
		Port:           host.EffectivePort(env.SSHPort),
		User:           host.EffectiveUser(env.SSHUser),
		PrivateKeyFile: env.SSHPrivateKeyFile,
		KnownHostsFile: env.SSHKnownHosts,
		HostKeyPolicy:  env.SSHHostKeyPolicy,
	}
}
