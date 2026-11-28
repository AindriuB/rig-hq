create table tasks (
    realm_id         bigint not null references realms(id),
    repo_key         text not null,
    task_id          text not null,
    short            text not null default '',
    slug             text not null default '',
    title            text not null default '',
    state            text not null default '',
    previous         text not null default '',
    workflow_name    text not null default '',
    workflow_version bigint not null default 0,
    parent           text not null default '',
    external         text null,
    pr               bigint not null default 0,
    open_findings    bigint not null default 0,
    open_blocking    bigint not null default 0,
    rounds           bigint not null default 0,
    developers       text[] not null default '{}',
    event_count      bigint not null default 0,
    last_pos         bigint not null default 0,
    created          timestamptz not null,
    updated          timestamptz not null,
    ingested_at      timestamptz not null default now(),
    doc              bytea not null,
    primary key (realm_id, repo_key, task_id)
);

create index tasks_updated_idx on tasks (realm_id, updated desc, repo_key, task_id);
create index tasks_external_idx on tasks (realm_id, external);
create index tasks_parent_idx on tasks (realm_id, repo_key, parent);
