alter table developers add column last_event_at timestamptz null;

update developers d set last_event_at = e.t
from (select realm_id, developer, max(time) as t from events group by realm_id, developer) e
where e.realm_id = d.realm_id and e.developer = d.subject;
