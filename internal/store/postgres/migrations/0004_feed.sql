alter table events add column xact xid8 not null default pg_current_xact_id();

create index events_feed_idx on events (realm_id, xact, pos);
