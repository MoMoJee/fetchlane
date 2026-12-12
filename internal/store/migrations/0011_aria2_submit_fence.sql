-- Older builds could have issued aria2.addUri before recording its reply.
UPDATE tasks SET submit_started=1 WHERE backend='aria2' AND state IN ('dispatching','reconciling','cancel_requested');
