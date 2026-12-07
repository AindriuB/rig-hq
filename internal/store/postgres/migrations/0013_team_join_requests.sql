create table team_join_requests (
    id           bigint generated always as identity primary key,
    realm_id     bigint not null references realms(id),
    team         text not null,
    requested_by text not null,
    token_id     text null,
    requested_at timestamptz not null default now(),
    status       text not null default 'pending' check (status in ('pending','approved','rejected')),
    decided_by   text null,
    decided_at   timestamptz null
);

create unique index team_join_requests_pending_idx
    on team_join_requests (realm_id, team, requested_by) where status = 'pending';
