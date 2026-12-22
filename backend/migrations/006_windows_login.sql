-- Migration 006: the Windows templates' login comes back.

-- 004 emptied every console template's connection_config with the RDP
-- settings, and with them the two Windows templates' fixed knf/knf login.
-- Windows does not use cloud-init, so the VM's generated password is not its
-- login: the Password buttons must copy this one (Instances.getLogin). By
-- image alias, as 003 named them; a config someone has set since is kept.
UPDATE templates SET connection_config = '{"username": "knf", "password": "knf"}'
 WHERE image IN ('win10-vulnbox-template', 'win7-ransomware-template')
   AND connection_config = '{}';
