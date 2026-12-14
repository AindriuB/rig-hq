create table review_heads (
    realm_id bigint not null references realms(id),
    repo_key text not null,
    task_id text not null,
    request_id text not null,
    sha text not null,
    observed_at timestamptz not null,
    primary key (realm_id, repo_key, task_id)
);
