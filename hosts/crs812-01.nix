# MikroTik CRS812-8DS-2DQ-2DDQ-RM (crs812-01, 192.168.3.20). Managed over the RouterOS REST API (Model B).
# Spark fabric switch. ether1 (management) → USW-Pro-XG-24 port 15.
# Bootstrap and management baseline: home-networking/ansible.
# Read-only API user: op://Infrastructure/mikrotik-crs812-01-nixfleet-ro/password
#   nixfleet network status crs812-01 --password-command \
#     "op read op://Infrastructure/mikrotik-crs812-01-nixfleet-ro/password"
{ ... }:
{
  nixfleet.host = {
    name = "crs812-01";
    base = "network";
    addr = "192.168.3.20";
  };

  nixfleet.network = {
    enable = true;
    vendor = "routeros";
    host = "192.168.3.20";
    user = "nixfleet";
    # The switch certificate comes from the Fleet CA v2 gateway intermediate (IP SAN).
    verifyTLS = true;
    caFile = "${../pki/fleet-root-ca-v2.crt}";
  };
}
