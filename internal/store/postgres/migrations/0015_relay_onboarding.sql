create table invites (
    id            text primary key,
    realm_id      bigint not null references realms(id),
    team          text not null,
    subject       text not null,
    code_hash     text not null unique,
    created_by    text not null,
    created_at    timestamptz not null,
    expires_at    timestamptz not null,
    used_at       timestamptz null,
    used_token_id text null,
    revoked_at    timestamptz null,
    foreign key (realm_id, team) references teams (realm_id, name) on delete cascade
);

alter table tokens add column repo_key text null;
alter table tokens add column parent_token_id text null references tokens(id);

create index tokens_parent_idx on tokens (parent_token_id);
create unique index tokens_relay_live_idx on tokens (realm_id, subject, name)
    where revoked_at is null and repo_key is not null;
