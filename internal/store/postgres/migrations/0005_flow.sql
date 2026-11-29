create table task_transitions (
    realm_id   bigint      not null references realms(id),
    repo_key   text        not null,
    task_id    text        not null,
    seq        int         not null,
    event_id   text        not null,
    at         timestamptz not null,
    from_state text        not null,
    to_state   text        not null,
    developer  text        not null,
    primary key (realm_id, repo_key, task_id, event_id)
);

create index task_transitions_state_idx on task_transitions (realm_id, to_state, at);
create index task_transitions_repo_idx on task_transitions (realm_id, repo_key, at);

alter table tasks add column started_at timestamptz null;
alter table tasks add column closed_at timestamptz null;
