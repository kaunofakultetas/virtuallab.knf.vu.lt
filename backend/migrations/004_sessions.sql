-- Migration 004: browser sessions replace Guacamole (stage 3c).

-- A desktop is now the VM's own screen over SPICE, through Incus: nothing is
-- RDP any more, so the RDP credentials go with the name.
ALTER TYPE connection_type RENAME VALUE 'guacamole' TO 'console';
ALTER TABLE templates ALTER COLUMN connection_type SET DEFAULT 'console';
UPDATE templates SET connection_config = '{}' WHERE connection_type = 'console';

ALTER TABLE users DROP COLUMN guac_password;
DELETE FROM metadata WHERE key LIKE 'settings.guacamole.%';
