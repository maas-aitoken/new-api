package attemptlog

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

var (
	writerOnce sync.Once
	writerMu   sync.RWMutex
	recordChan chan *model.RelayAttempt
	flushChan  = make(chan chan struct{})
	dropped    atomic.Int64
)

// Flush waits until every record enqueued before the call has been written.
// Tests use it before tearing down the database; with telemetry disabled it
// returns immediately.
func Flush() {
	writerMu.RLock()
	started := recordChan != nil
	writerMu.RUnlock()
	if !started {
		return
	}
	done := make(chan struct{})
	flushChan <- done
	<-done
}

// enqueue hands a record to the async writer. It never blocks the relay path:
// if the buffer is full the record is dropped and counted, because a telemetry
// backlog must not become relay backpressure.
func enqueue(attempt *model.RelayAttempt) {
	writerOnce.Do(startWriter)
	writerMu.RLock()
	ch := recordChan
	writerMu.RUnlock()
	if ch == nil {
		return
	}
	select {
	case ch <- attempt:
	default:
		if n := dropped.Add(1); n == 1 || n%1000 == 0 {
			common.SysError(fmt.Sprintf("attemptlog: buffer full, dropped %d records so far", n))
		}
	}
}

func startWriter() {
	c := loadConfig()
	if !c.enabled {
		return
	}
	writerMu.Lock()
	recordChan = make(chan *model.RelayAttempt, c.bufferSize)
	ch := recordChan
	writerMu.Unlock()
	go runWriter(c, ch)
}

func runWriter(c config, ch chan *model.RelayAttempt) {
	defer func() {
		if r := recover(); r != nil {
			common.SysError(fmt.Sprintf("attemptlog: writer panicked, restarting: %v", r))
			go runWriter(c, ch)
		}
	}()

	ticker := time.NewTicker(time.Duration(c.flushMillis) * time.Millisecond)
	defer ticker.Stop()

	batch := make([]*model.RelayAttempt, 0, c.batchSize)
	for {
		select {
		case attempt, ok := <-ch:
			if !ok {
				flush(batch)
				return
			}
			batch = append(batch, attempt)
			if len(batch) >= c.batchSize {
				flush(batch)
				batch = batch[:0]
			}
		case <-ticker.C:
			if len(batch) > 0 {
				flush(batch)
				batch = batch[:0]
			}
		case done := <-flushChan:
			// Drain the buffered channel first: Flush promises everything
			// enqueued before the call is written, not just the current batch.
			batch = drainPending(ch, batch)
			flushDone(batch, done)
			batch = batch[:0]
		}
	}
}

// drainPending collects records already sitting in the buffer without blocking.
func drainPending(ch chan *model.RelayAttempt, batch []*model.RelayAttempt) []*model.RelayAttempt {
	for {
		select {
		case attempt, ok := <-ch:
			if !ok {
				return batch
			}
			batch = append(batch, attempt)
		default:
			return batch
		}
	}
}

// flushDone always releases the Flush caller, even if the write panics and the
// writer restarts.
func flushDone(batch []*model.RelayAttempt, done chan struct{}) {
	defer close(done)
	flush(batch)
}

func flush(batch []*model.RelayAttempt) {
	if len(batch) == 0 {
		return
	}
	if err := model.BatchInsertRelayAttempts(batch); err != nil {
		common.SysError(fmt.Sprintf("attemptlog: failed to insert %d records: %v", len(batch), err))
	}
}
