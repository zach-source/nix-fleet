# MikroTik CRS520-4XS-16XQ-RM (crs520-01, 192.168.3.21). Managed over the RouterOS REST API (Model B).
# Server switch. ether1 (management) → USW-Pro-XG-24 port 14.
# Bootstrap and management baseline: home-networking/ansible.
# Read-only API user: op://Infrastructure/mikrotik-crs520-01-nixfleet-ro/password
#   nixfleet network status crs520-01 --password-command \
#     "op read op://Infrastructure/mikrotik-crs520-01-nixfleet-ro/password"
{ ... }:
{
  nixfleet.host = {
    name = "crs520-01";
    base = "network";
    addr = "192.168.3.21";
  };

  nixfleet.network = {
    enable = true;
    vendor = "routeros";
    host = "192.168.3.21";
    user = "nixfleet";
    # ponytail: self-signed certificate until the Fleet CA v2 certificate is in; then set caFile + verifyTLS.
    verifyTLS = false;
  };
}
