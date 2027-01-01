#!/bin/bash
# creates a Container configuration file from the base configuration.

# Update endpoints to use host.docker.internal for local development
sed 's|- url: "http://localhost:|- url: "http://host.docker.internal:|g; s|- url: "http://127\.0\.0\.1:|- url: "http://host.docker.internal:|g' config/config.yaml > config/docker.yaml

# update the lmstudio port from 11234 to 1234 (default)
sed -i 's|http://host.docker.internal:11234|http://host.docker.internal:1234|g' config/docker.yaml

# update the host: "localhost" to be 0.0.0.0 for Docker compatibility
sed -i 's|host: "localhost"|host: "0.0.0.0"|g' config/docker.yaml

# update the header  from '# Olla Configuration (default)' to '# Olla Configuration (docker)'
sed -i 's|# Olla Configuration (default)|# Olla Configuration (docker)|g' config/docker.yaml

# Write out the access policy, which is only a comment in the default config, and widen it to the
# private ranges: traffic through a published port arrives from the bridge gateway (172.17.0.1),
# so the default of this machine alone would 403.
sed -i '/^  # access_policy:$/,/^  #     - "localhost"$/s|^  # |  |
s|^      - "::1/128"$|      - "::1/128"\n      - "10.0.0.0/8"\n      - "172.16.0.0/12"\n      - "192.168.0.0/16"|' config/docker.yaml

# The comment says that it is open to this machine only, which is not so in this flavour.
sed -i '/^# Without allowed_cidrs it is open to this machine/,/needs to appear in allowed_hosts\.$/c\
# allowed_cidrs has the private ranges below so that the dashboard loads through a\
# published port without extra configuration. Tighten it here if the host sits on an\
# untrusted LAN. IP-literal Hosts (127.0.0.1, [::1]) are auto-accepted, so only the\
# non-IP "localhost" needs to appear in allowed_hosts.' config/docker.yaml

# The rewrites above match on exact text, so a reformat of config.yaml would silently ship an
# image whose dashboard 403s. Fail the build instead.
for line in '  access_policy:' '      - "172.16.0.0/12"' '    allowed_hosts:' '# allowed_cidrs has the private ranges below so that the dashboard loads through a'; do
	if ! grep -qxF -- "$line" config/docker.yaml; then
		echo "generate-container-config: the dashboard's access policy was not written - check the dashboard block in config/config.yaml" >&2
		exit 1
	fi
done
