-- Configured LAN address remains visible even when telemetry is unavailable.
alter table hosts add column address text not null default '';
