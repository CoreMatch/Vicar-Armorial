package bot

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/CoreMatch/Vicar/bridge"
	"github.com/CoreMatch/Vicar/bridgeapi"
)

const portalRequestsPerMinute = 5

const portalQueueSchema = `
CREATE TABLE IF NOT EXISTS portal_mention (id TEXT PRIMARY KEY, admitted INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS portal_queue (
	id TEXT PRIMARY KEY, sender TEXT NOT NULL, group_id TEXT NOT NULL, message_id TEXT NOT NULL,
	message_idx TEXT NOT NULL, reference TEXT NOT NULL, quoted INTEGER NOT NULL,
	destination TEXT NOT NULL, question TEXT NOT NULL, answer TEXT NOT NULL DEFAULT '',
	started INTEGER, running INTEGER NOT NULL DEFAULT 0, finished INTEGER
);
CREATE INDEX IF NOT EXISTS portal_queue_rate ON portal_queue (sender, started);
CREATE INDEX IF NOT EXISTS portal_queue_pending ON portal_queue (sender) WHERE finished IS NULL;
UPDATE portal_queue SET running=0 WHERE running=1;
`

type portalJob struct {
	event                         bridge.Event
	id, destination, text, answer string
}

func (p *portalChat) enqueue(event bridge.Event, destination, text string) error {
	identity, _ := json.Marshal([]string{p.adapter.Instance(), event.Group, event.ID})
	id := bridgeapi.Fingerprint(string(identity))
	sender := ""
	if event.Sender != "" {
		sender = bridgeapi.Fingerprint(p.adapter.Instance() + "\x00" + event.Sender)
	}
	_, err := p.db.ExecContext(p.ctx, `INSERT OR IGNORE INTO portal_queue
		(id,sender,group_id,message_id,message_idx,reference,quoted,destination,question)
		SELECT ?,?,?,?,?,?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM portal_mention WHERE id=?)`,
		id, sender, event.Group, event.ID, event.MessageIndex, event.Reference, event.Quoted, destination, text, id)
	return err
}

func (p *portalChat) claim(now time.Time) (portalJob, error) {
	var job portalJob
	err := p.db.QueryRowContext(p.ctx, `UPDATE portal_queue SET running=1, started=COALESCE(started,?)
		WHERE rowid=(
			SELECT q.rowid FROM portal_queue q
			WHERE q.finished IS NULL AND q.running=0
			AND q.rowid=(SELECT MIN(head.rowid) FROM portal_queue head WHERE head.sender=q.sender AND head.finished IS NULL)
			AND (q.started IS NOT NULL OR (
				SELECT COUNT(*) FROM portal_queue recent WHERE recent.sender=q.sender AND recent.started>?
			)<?)
			ORDER BY q.rowid LIMIT 1
		) RETURNING id,sender,group_id,message_id,message_idx,reference,quoted,destination,question,answer`,
		now.UnixMilli(), now.Add(-time.Minute).UnixMilli(), portalRequestsPerMinute,
	).Scan(&job.id, &job.event.Sender, &job.event.Group, &job.event.ID, &job.event.MessageIndex,
		&job.event.Reference, &job.event.Quoted, &job.destination, &job.text, &job.answer)
	return job, err
}

func (p *portalChat) notifyQueue() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *portalChat) dispatch() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-ticker.C:
		case <-p.wake:
		}
		for p.ctx.Err() == nil && len(p.slots) < cap(p.slots) {
			job, err := p.claim(time.Now())
			if err != nil {
				if !errors.Is(err, sql.ErrNoRows) && p.ctx.Err() == nil {
					slog.Warn("Could not claim a queued Portal Chat question", "error", err)
				}
				break
			}
			p.slots <- struct{}{}
			p.wg.Go(func() {
				defer func() {
					<-p.slots
					p.notifyQueue()
				}()
				if err := p.process(job); err != nil && p.ctx.Err() == nil {
					slog.Warn("Could not update a queued Portal Chat question", "error", err)
					if _, err := p.db.ExecContext(p.ctx, "UPDATE portal_queue SET running=0 WHERE id=?", job.id); err != nil {
						slog.Warn("Could not return Portal Chat question to the queue", "error", err)
					}
				}
			})
		}
	}
}

func (p *portalChat) finishJob(id string) error {
	_, err := p.db.ExecContext(p.ctx, `UPDATE portal_queue SET finished=?, running=0,
		group_id='', message_id='', message_idx='', reference='', quoted=0, destination='', question='', answer=''
		WHERE id=?`, time.Now().UnixMilli(), id)
	return err
}
