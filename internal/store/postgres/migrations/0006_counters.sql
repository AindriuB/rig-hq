create table task_counters (
    realm_id bigint not null references realms(id),
    repo_key text   not null,
    task_id  text   not null,
    name     text   not null,
    value    bigint not null,
    primary key (realm_id, repo_key, task_id, name)
);

create index task_counters_name_idx on task_counters (realm_id, name);
