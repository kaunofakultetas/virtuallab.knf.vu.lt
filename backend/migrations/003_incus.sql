-- Migration 003: VMs move to Incus; the V1 network, Proxmox and the network
-- reconciliation records go (stage 3b).

-- V1 rows name Proxmox VMs and VLANs, which do not exist on the Incus host.
-- Student VMs are not migrated (proposal: Stages, Rollback).
DELETE FROM instances;
DELETE FROM network_groups;                              -- cascades group_peerings

-- A group is now an owner, a profile and a slot: 10.200.<slot>.0/24. It exists
-- while it has VMs. The slot was generated from vlan_tag; it is allocated now.
ALTER TABLE network_groups
    DROP CONSTRAINT IF EXISTS network_groups_allocation_tuple_check,
    DROP CONSTRAINT IF EXISTS network_groups_allocation_pool_check,
    DROP CONSTRAINT IF EXISTS network_groups_allocation_state_check;
ALTER TABLE network_groups ALTER COLUMN slot DROP EXPRESSION;   -- before vlan_tag goes
ALTER TABLE network_groups ALTER COLUMN slot SET NOT NULL;      -- UNIQUE and 0..254 stay (002)
ALTER TABLE network_groups
    DROP COLUMN vlan_tag, DROP COLUMN vnet_name, DROP COLUMN subnet_cidr,
    DROP COLUMN state, DROP COLUMN desired_revision, DROP COLUMN applied_revision,
    DROP COLUMN last_error, DROP COLUMN updated_at;
DROP TYPE network_group_state;
-- An empty group leaves with its owner; one with VMs blocks the delete (below).
ALTER TABLE network_groups DROP CONSTRAINT network_groups_owner_id_fkey,
    ADD CONSTRAINT network_groups_owner_id_fkey
        FOREIGN KEY (owner_id) REFERENCES users(vu_id) ON DELETE CASCADE;

-- An instance always has a group and an address, and its own VM password
-- (cloud-init sets it). Its Incus name, tap and MAC are derived from its id.
ALTER TABLE instances DROP COLUMN proxmox_id, DROP COLUMN data, DROP COLUMN quarantined;
ALTER TABLE instances ADD COLUMN vm_password TEXT NOT NULL;
ALTER TABLE instances ALTER COLUMN network_group_id SET NOT NULL, ALTER COLUMN ip_host SET NOT NULL;
ALTER TABLE instances DROP CONSTRAINT instances_network_group_id_fkey,
    ADD CONSTRAINT instances_network_group_id_fkey
        FOREIGN KEY (network_group_id) REFERENCES network_groups(id) ON DELETE RESTRICT;
ALTER TYPE proxmox_status RENAME TO vm_status;            -- running, stopped, suspended

-- A template names an Incus image alias and sizes the VM. The image's
-- properties.firmware says how it boots. Two templates may share an image.
ALTER TABLE templates RENAME COLUMN proxmox_id TO image;
ALTER TABLE templates DROP CONSTRAINT templates_proxmox_id_key;
ALTER TABLE templates DROP COLUMN nic_model;
DROP TYPE nic_model;
ALTER TABLE templates
    ADD COLUMN cpu SMALLINT NOT NULL DEFAULT 2 CONSTRAINT templates_cpu_range CHECK (cpu BETWEEN 1 AND 64),
    ADD COLUMN memory_mib INT NOT NULL DEFAULT 4096
        CONSTRAINT templates_memory_range CHECK (memory_mib BETWEEN 256 AND 262144);
-- The production templates, by Proxmox VMID, to the image names they were
-- saved under (v2-templates/, imported with these aliases).
UPDATE templates SET image = CASE image
    WHEN '9000' THEN 'attacker-kali-template'
    WHEN '9001' THEN 'win7-ransomware-template'
    WHEN '9002' THEN 'openvas-template'
    WHEN '9004' THEN 'win10-vulnbox-template'
    ELSE image END;

DROP TABLE network_reconciliation_attempts;
DELETE FROM users WHERE vu_id IN ('system-drift-reconciler', 'deleted-user');
DELETE FROM metadata
 WHERE key LIKE 'settings.network.%' OR key LIKE 'settings.proxmox.%'
    OR key IN ('settings.instances.ipWaitTimeoutMs', 'settings.instances.ipPollIntervalMs');
