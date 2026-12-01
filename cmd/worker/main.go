package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/joho/godotenv"
	amqp091 "github.com/rabbitmq/amqp091-go"

	"github.com/AidanM324/job-queue/internal/job"
	"github.com/AidanM324/job-queue/internal/queue"
	"github.com/AidanM324/job-queue/internal/store"
)

type queuedMessage struct {
	ID      string          `json:"id"`
	Payload json.RawMessage `json:"payload"`
}

const maxRetries = 5

func getRetryCount(msg amqp091.Delivery) int {
	if val, ok := msg.Headers["x-retry-count"]; ok {
		if count, ok := val.(int32); ok {
			return int(count)
		}
	}
	return 0
}

func backoffDelay(retryCount int) int {
	// 2s, 4s, 8s, 16s, 32s ... in milliseconds
	return 2000 * (1 << retryCount)
}

func main() {
	if err := godotenv.Load(); err != nil {
		fmt.Println("Warning: no .env file found")
	}

	ctx := context.Background()

	conn, ch, err := queue.Connect()
	if err != nil {
		fmt.Println("Error connecting to RabbitMQ:", err)
		return
	}
	defer conn.Close()
	defer ch.Close()

	db, err := store.Connect(ctx)
	if err != nil {
		fmt.Println("Error connecting to Postgres:", err)
		return
	}
	defer db.Close()

	if err := queue.DeclareRetryQueues(ch); err != nil {
		fmt.Println("Error declaring retry queues:", err)
		return
	}

	// Give this worker only one unacknowledged job at a time, so work is
	// shared fairly and a crash only affects one job.
	if err := ch.Qos(1, 0, false); err != nil {
		fmt.Println("Error setting prefetch:", err)
		return
	}

	msgs, err := queue.ConsumeJobs(ch)
	if err != nil {
		fmt.Println("Error consuming jobs:", err)
		return
	}

	fmt.Println("Worker service started, waiting for jobs...")

	for msg := range msgs {
		var qm queuedMessage
		if err := json.Unmarshal(msg.Body, &qm); err != nil {
			fmt.Println("Failed to parse message:", err)
			msg.Ack(false)
			continue
		}

		fmt.Println("Processing job:", qm.ID)

		if status, err := store.GetJobStatus(ctx, db, qm.ID); err == nil && status == "done" {
			fmt.Println("Job already done, skipping duplicate delivery:", qm.ID)
			msg.Ack(false)
			continue
		}

		store.UpdateJobStatus(ctx, db, qm.ID, "running")

		var emailJob job.EmailJob
		if err := json.Unmarshal(qm.Payload, &emailJob); err != nil {
			fmt.Println("Failed to parse email job:", err)
			store.UpdateJobStatus(ctx, db, qm.ID, "failed")
			msg.Ack(false)
			continue
		}

		if ms, _ := strconv.Atoi(os.Getenv("WORKER_SIMULATE_DELAY_MS")); ms > 0 {
			fmt.Printf("Simulating %dms of work on job %s...\n", ms, qm.ID)
			time.Sleep(time.Duration(ms) * time.Millisecond)
		}

		if err := job.SendEmail(emailJob); err != nil {
			retryCount := getRetryCount(msg)
			fmt.Printf("Failed to send email (attempt %d): %v\n", retryCount+1, err)

			if retryCount >= maxRetries {
				fmt.Println("Max retries exceeded, sending to dead-letter queue:", qm.ID)
				if err := queue.PublishToDeadLetter(ch, msg.Body); err != nil {
					fmt.Println("Failed to publish to dead-letter queue, requeueing:", err)
					msg.Nack(false, true)
					continue
				}
				store.UpdateJobStatus(ctx, db, qm.ID, "dead")
				msg.Ack(false)
				continue
			}

			delay := backoffDelay(retryCount)
			fmt.Printf("Retrying in %dms\n", delay)
			if err := queue.RepublishWithDelay(ch, msg.Body, retryCount+1, delay); err != nil {
				fmt.Println("Failed to republish for retry, requeueing:", err)
				msg.Nack(false, true)
				continue
			}
			store.UpdateJobStatus(ctx, db, qm.ID, "failed")

			if err := store.UpdateRetryCount(ctx, db, qm.ID, retryCount+1); err != nil {
				fmt.Println("Failed to record retry count:", err)
			}
			msg.Ack(false) // safe: the retry copy is already in jobs_retry
			continue
		}

		fmt.Println("Email sent to:", emailJob.To)
		store.UpdateJobStatus(ctx, db, qm.ID, "done")

		if err := msg.Ack(false); err != nil {
			fmt.Println("Error acknowledging job:", err)
			continue
		}
		fmt.Println("Job acknowledged")
	}
}
