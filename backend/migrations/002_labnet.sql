-- Migration 002: what labnet's policy snapshot needs (stage 3a).
-- Additive only: V1 code keeps working on a database with this applied.

-- The profile switch for ARP/IP spoofing within a group (labnet allow_spoofing).
ALTER TABLE lab_profiles ADD COLUMN allow_spoofing BOOLEAN NOT NULL DEFAULT FALSE;

-- The group's slot: its subnet is 10.200.<slot>.0/24. Derived from the V1 VLAN
-- until stage 3b, whose migration drops the expression and vlan_tag. labnet
-- reserves slot 255 for labnet-access, so VLAN 2255 now fails one group's
-- allocation instead of making every snapshot invalid.
ALTER TABLE network_groups ADD COLUMN slot SMALLINT
    GENERATED ALWAYS AS (vlan_tag - 2000) STORED UNIQUE
    CONSTRAINT network_groups_slot_range CHECK (slot BETWEEN 0 AND 254);

-- A VM's host number in its group's /24 (.1 is the gateway). Its IPv4
-- address and MAC are derived from it and the slot (src/labnet.ts), so they
-- cannot disagree with the group. The lowest free number is taken at
-- creation and reused once the instance row is gone.
ALTER TABLE instances ADD COLUMN ip_host SMALLINT
    CONSTRAINT instances_ip_host_range CHECK (ip_host BETWEEN 2 AND 254);
ALTER TABLE instances ADD CONSTRAINT instances_group_ip_host_key UNIQUE (network_group_id, ip_host);

-- The generation of each policy snapshot pushed to labnet: read in the same
-- transaction as the snapshot, so a newer snapshot always has a higher one.
CREATE SEQUENCE labnet_generation;
