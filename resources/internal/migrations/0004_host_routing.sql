-- Optional priority-ordered work routing policy and drain flag per host.
alter table hosts add column routing text;
alter table hosts add column drained integer not null default 0;
