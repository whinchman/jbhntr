package generator

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/whinchman/jobhuntr/internal/models"
	"github.com/whinchman/jobhuntr/internal/pdf"
	"github.com/whinchman/jobhuntr/internal/store"
)

// WorkerStore is the subset of store.Store the Worker needs.
type WorkerStore interface {
	GetUser(ctx context.Context, id int64) (*models.User, error)
	GetJob(ctx context.Context, userID int64, id int64) (*models.Job, error)
	ListJobs(ctx context.Context, userID int64, f store.ListJobsFilter) ([]models.Job, error)
	UpdateJobStatus(ctx context.Context, userID int64, id int64, status models.JobStatus) error
	UpdateJobGenerated(ctx context.Context, userID int64, id int64, resumeHTML, coverHTML, resumeMarkdown, coverMarkdown, resumePDF, coverPDF string) error
	UpdateJobError(ctx context.Context, userID int64, id int64, errMsg string) error
}

// Worker polls for approved jobs, generates documents, and converts them to PDF.
type Worker struct {
	store        WorkerStore
	generator    Generator
	converter    pdf.Converter
	outputDir    string
	resumePath   string
	pollInterval time.Duration
	logger       *slog.Logger
}

// NewWorker creates a Worker. pollInterval=0 defaults to 30s.
func NewWorker(store WorkerStore, gen Generator, conv pdf.Converter, outputDir, resumePath string, pollInterval time.Duration, logger *slog.Logger) *Worker {
	if pollInterval <= 0 {
		pollInterval = 30 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Worker{
		store:        store,
		generator:    gen,
		converter:    conv,
		outputDir:    outputDir,
		resumePath:   resumePath,
		pollInterval: pollInterval,
		logger:       logger,
	}
}

// Start runs the worker loop until ctx is cancelled.
func (w *Worker) Start(ctx context.Context) {
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()
	w.logger.Info("generator worker started", "interval", w.pollInterval)
	for {
		select {
		case <-ctx.Done():
			w.logger.Info("generator worker stopped")
			return
		case <-ticker.C:
			if err := w.processApproved(ctx); err != nil {
				w.logger.Error("worker process error", "error", err)
			}
		}
	}
}

// processApproved queries for approved jobs and generates documents for each.
func (w *Worker) processApproved(ctx context.Context) error {
	// userID=0: worker processes jobs across all users (unscoped query).
	jobs, err := w.store.ListJobs(ctx, 0, store.ListJobsFilter{Status: models.StatusApproved})
	if err != nil {
		return fmt.Errorf("worker: list approved jobs: %w", err)
	}

	for _, job := range jobs {
		w.processJob(ctx, job)
	}
	return nil
}

func (w *Worker) processJob(ctx context.Context, job models.Job) {
	log := w.logger.With("job_id", job.ID, "title", job.Title)

	// userID=0: worker processes jobs across all users (unscoped query).
	if err := w.store.UpdateJobStatus(ctx, 0, job.ID, models.StatusGenerating); err != nil {
		log.Error("failed to set status generating", "error", err)
		return
	}

	// Load resume: prefer per-user resume_markdown from the DB; fall back to
	// the shared file path for single-user / legacy setups.
	baseResume := ""
	user, err := w.store.GetUser(ctx, job.UserID)
	if err != nil {
		log.Error("failed to load user for job", "error", err, "user_id", job.UserID)
		w.failJob(ctx, job.ID, fmt.Sprintf("failed to load user %d: %s", job.UserID, err.Error()))
		return
	}

	if user.ResumeMarkdown != "" {
		baseResume = user.ResumeMarkdown
	} else if w.resumePath != "" {
		log.Warn("user has no resume stored, falling back to file", "user_id", job.UserID, "path", w.resumePath)
		data, err := os.ReadFile(w.resumePath)
		if err != nil {
			log.Error("failed to read base resume file", "error", err, "path", w.resumePath)
		} else {
			baseResume = string(data)
		}
	}

	if baseResume == "" {
		msg := fmt.Sprintf("user %d has no resume: upload a resume before generating documents", job.UserID)
		log.Error("aborting generation: empty resume", "user_id", job.UserID)
		w.failJob(ctx, job.ID, msg)
		return
	}

	resumeMD, resumeHTML, coverMD, coverHTML, err := w.generator.Generate(ctx, job, baseResume)
	if err != nil {
		log.Error("generation failed", "error", err)
		w.failJob(ctx, job.ID, err.Error())
		return
	}

	// PDF conversion is optional: if no converter is available, skip it gracefully.
	resumePDF, coverPDF := "", ""
	if w.converter != nil {
		jobDir := filepath.Join(w.outputDir, fmt.Sprintf("%d", job.ID))
		resumePDF = filepath.Join(jobDir, "resume.pdf")
		coverPDF = filepath.Join(jobDir, "cover_letter.pdf")

		if err := w.converter.PDFFromHTML(ctx, resumeHTML, resumePDF); err != nil {
			log.Warn("resume pdf conversion failed (non-fatal)", "error", err)
			resumePDF = ""
		}
		if err := w.converter.PDFFromHTML(ctx, coverHTML, coverPDF); err != nil {
			log.Warn("cover letter pdf conversion failed (non-fatal)", "error", err)
			coverPDF = ""
		}
	}

	// userID=0: worker processes jobs across all users (unscoped query).
	if err := w.store.UpdateJobGenerated(ctx, 0, job.ID, resumeHTML, coverHTML, resumeMD, coverMD, resumePDF, coverPDF); err != nil {
		log.Error("failed to save generated paths", "error", err)
		w.failJob(ctx, job.ID, err.Error())
		return
	}

	// userID=0: worker processes jobs across all users (unscoped query).
	if err := w.store.UpdateJobStatus(ctx, 0, job.ID, models.StatusComplete); err != nil {
		log.Error("failed to set status complete", "error", err)
		return
	}

	log.Info("job generation complete", "resume_pdf", resumePDF, "cover_pdf", coverPDF)
}

func (w *Worker) failJob(ctx context.Context, id int64, errMsg string) {
	// userID=0: worker processes jobs across all users (unscoped query).
	if err := w.store.UpdateJobError(ctx, 0, id, errMsg); err != nil {
		w.logger.Error("failed to set job error", "job_id", id, "error", err)
	}
}
