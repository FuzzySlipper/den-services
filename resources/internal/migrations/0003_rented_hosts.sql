-- A rented machine leaves the list by itself when its samples stop.
alter table hosts add column rented integer not null default 0;
