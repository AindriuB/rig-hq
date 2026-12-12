create table workflow_checks (
    realm_id bigint not null references realms(id),
    repo_key text not null,
    task_id text not null,
    last_pos bigint not null,
    observed_at timestamptz not null,
    observation jsonb not null,
    primary key (realm_id, repo_key, task_id)
);
