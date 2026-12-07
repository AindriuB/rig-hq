create table repo_registrations (
    id           bigint generated always as identity primary key,
    realm_id     bigint not null references realms(id),
    repo_key     text not null,
    team         text not null,
    requested_by text not null,
    token_id     text null,
    requested_at timestamptz not null default now(),
    status       text not null check (status in ('pending', 'mapped', 'approved', 'rejected')),
    decided_by   text null,
    decided_at   timestamptz null
);

create unique index repo_registrations_pending_idx
    on repo_registrations (realm_id, team, repo_key) where status = 'pending';
