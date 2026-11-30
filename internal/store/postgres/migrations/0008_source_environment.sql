alter table sources add column environment text null;

create index events_clone_idx on events (realm_id, repo_key, clone_id, task_id);
