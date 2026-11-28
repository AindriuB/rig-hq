create table realms (
    id   bigint primary key,
    name text not null unique
);

insert into realms (id, name) values (1, 'default');

create table events (
    realm_id    bigint not null references realms(id),
    pos         bigint generated always as identity,
    id          text not null,
    repo_key    text not null,
    task_id     text not null default '',
    clone_id    text not null default '',
    developer   text not null default '',
    seq         int not null,
    v           int not null,
    kind        text not null,
    actor       text not null,
    time        timestamptz not null,
    received_at timestamptz not null default now(),
    data        jsonb null,
    raw         bytea not null,
    unique (realm_id, id)
);

create index events_task_idx on events (realm_id, repo_key, task_id, seq, id);

create table tokens (
    id         text primary key,
    realm_id   bigint not null references realms(id),
    subject    text not null,
    name       text not null,
    scopes     text[] not null default '{}',
    hash       text not null unique,
    created_at timestamptz not null,
    expires_at timestamptz not null,
    revoked_at timestamptz null
);
