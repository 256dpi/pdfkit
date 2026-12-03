package pdfkit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/256dpi/aside"
	"github.com/256dpi/serve"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/log"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

// ErrQueueTimeout is returned if a job timed out while queueing.
var ErrQueueTimeout = errors.New("queue timeout")

// ErrProcessTimeout is returned if a job timed out while processing.
var ErrProcessTimeout = errors.New("process timeout")

// ErrClosed is returned if the printer has been closed.
var ErrClosed = errors.New("closed")

// ErrBrowserTimeout is returned if the browser did not start or close within
// the browser timeout, after which it has been killed.
var ErrBrowserTimeout = errors.New("browser timeout")

// DefaultBrowserTimeout is the browser timeout of a config that sets none.
const DefaultBrowserTimeout = 30 * time.Second

var awaitFonts = `
	(async function() {
		await document.fonts.ready;
		return true;
	})();
`

// LogError may be returned if the processing failed due to a page error.
type LogError struct {
	Lines []string
}

func (e *LogError) Error() string {
	return strings.Join(e.Lines, "\n")
}

type job struct {
	context context.Context
	done    chan struct{}
	secret  string
	url     string
	file    []byte
	assets  map[string][]byte
	result  []byte
	error   error
}

// Config defines a printer configuration.
type Config struct {
	QueueSize   int
	Concurrency int
	ServerPort  int
	Logger      func(interface{})
	NoSandBox   bool

	// ExecPath is the browser to run. If empty, Chrome or Chromium is looked
	// up where chromedp finds them.
	ExecPath string

	// BrowserTimeout bounds how long the printer waits for the browser to
	// start and to close, after which it kills it. Defaults to
	// DefaultBrowserTimeout.
	BrowserTimeout time.Duration
}

// Printer prints web pages as PDFs.
type Printer struct {
	context context.Context
	cancel  func()
	queue   chan *job
	server  *aside.Task
	addr    string
	timeout time.Duration
	group   sync.WaitGroup
	jobs    sync.Map
	mutex   sync.RWMutex
	logger  func(interface{})
}

// CreatePrinter will create a new printer.
func CreatePrinter(config Config) (*Printer, error) {
	// check config
	if config.QueueSize < 0 {
		return nil, fmt.Errorf("negative queue size")
	} else if config.Concurrency <= 0 {
		return nil, fmt.Errorf("negative or zero concurrency")
	} else if config.ServerPort <= 0 {
		return nil, fmt.Errorf("negative server port")
	} else if config.BrowserTimeout < 0 {
		return nil, fmt.Errorf("negative browser timeout")
	}

	// set default browser timeout
	if config.BrowserTimeout == 0 {
		config.BrowserTimeout = DefaultBrowserTimeout
	}

	// prepare context
	ctx := context.Background()

	// create allocator, the default options run headless and include flags
	// needed in containers, e.g. to not rely on a large shared memory
	execOpts := chromedp.DefaultExecAllocatorOptions[:]
	if config.NoSandBox {
		execOpts = append(execOpts, chromedp.NoSandbox)
	}
	if config.ExecPath != "" {
		execOpts = append(execOpts, chromedp.ExecPath(config.ExecPath))
	}
	ctx, cancel1 := chromedp.NewExecAllocator(ctx, execOpts...)

	// wrap context context
	ctx, cancel2 := chromedp.NewContext(ctx)

	// ensure cleanup
	var success bool
	defer func() {
		if !success {
			_ = chromedp.Cancel(ctx)
			cancel2()
			cancel1()
		}
	}()

	// allocate browser, killing it if it does not answer in time, as chromedp
	// waits for it without a deadline: a browser that never answers, such as
	// one that is being updated or starts under heavy load, would otherwise
	// block the caller forever
	err := bounded(config.BrowserTimeout, func() error {
		return chromedp.Do(ctx)
	}, func() {
		cancel2()
		cancel1()
	})
	if err != nil {
		return nil, err
	}

	// prepare printer
	p := &Printer{
		context: ctx,
		cancel: func() {
			cancel2()
			cancel1()
		},
		addr:    "http://0.0.0.0:" + strconv.Itoa(config.ServerPort),
		timeout: config.BrowserTimeout,
		queue:   make(chan *job, config.QueueSize),
		logger:  config.Logger,
	}

	// prepare server
	p.server = aside.New(func(cb func(func() error)) error {
		// create socket
		socket, err := net.Listen("tcp", ":"+strconv.Itoa(config.ServerPort))
		if err != nil {
			return err
		}

		// signal
		cb(func() error {
			return socket.Close()
		})

		// serve requests
		err = http.Serve(socket, http.HandlerFunc(p.handler))
		if err != nil && !errors.Is(err, net.ErrClosed) {
			return err
		}

		return nil
	})

	// verify server
	_, err = p.server.Verify(true)
	if err != nil {
		return nil, err
	}

	// run printer
	p.group.Add(config.Concurrency)
	for i := 0; i < config.Concurrency; i++ {
		go p.run()
	}

	// set flag
	success = true

	return p, nil
}

// PrintURL will print the provided URL as a PDF.
func (p *Printer) PrintURL(url string, timeout time.Duration) ([]byte, error) {
	// wrap context
	ctx, cancel := context.WithTimeout(p.context, timeout)
	defer cancel()

	return p.process(&job{
		context: ctx,
		url:     url,
	})
}

// PrintFile will print the provided file and its assets as a PDF.
func (p *Printer) PrintFile(file []byte, timeout time.Duration, assets map[string][]byte) ([]byte, error) {
	// wrap context
	ctx, cancel := context.WithTimeout(p.context, timeout)
	defer cancel()

	return p.process(&job{
		context: ctx,
		file:    file,
		assets:  assets,
	})
}

func (p *Printer) process(job *job) ([]byte, error) {
	// create done
	job.done = make(chan struct{})

	// read secret
	secret := make([]byte, 16)
	_, err := rand.Read(secret)
	if err != nil {
		return nil, err
	}

	// set secret
	job.secret = hex.EncodeToString(secret)

	// ensure favicon.ico
	if job.assets == nil {
		job.assets = map[string][]byte{}
	}
	if job.assets["favicon.ico"] == nil {
		job.assets["favicon.ico"] = []byte("")
	}

	// queue job, holding a read lock so that Close does not close the queue
	// while the job is checked and sent
	p.mutex.RLock()
	if p.queue == nil {
		p.mutex.RUnlock()
		return nil, ErrClosed
	}
	select {
	case p.queue <- job:
		p.mutex.RUnlock()
	case <-job.context.Done():
		p.mutex.RUnlock()
		return nil, ErrQueueTimeout
	}

	// await finish
	select {
	case <-job.done:
	case <-job.context.Done():
		return nil, ErrProcessTimeout
	}

	return job.result, job.error
}

func (p *Printer) run() {
	// ensure done
	defer p.group.Done()

	for {
		// get job
		job, ok := <-p.queue
		if !ok {
			return
		}

		// read random ID
		id := makeID()

		// store job
		p.jobs.Store(id, job)

		// print url or file
		if job.url != "" {
			job.result, job.error = p.print(job.context, job.url, "")
		} else {
			data := id + "," + job.secret
			job.result, job.error = p.print(job.context, p.addr, data)
		}

		// delete job
		p.jobs.Delete(id)

		// signal done
		close(job.done)
	}
}

func (p *Printer) print(ctx context.Context, url, data string) ([]byte, error) {
	// verify server
	_, err := p.server.Verify(true)
	if err != nil {
		return nil, err
	}

	// create a tab in a new browser context and a new window, browsers do not
	// open a tab in a new browser context that has no window; the context
	// disposes the browser context when it is done, with a context of its own
	// so that it is also disposed if the job timed out
	ctx, cancel := chromedp.NewContext(ctx, chromedp.WithNewBrowserContext())
	defer cancel()

	// attach logger if available
	if p.logger != nil {
		err = chromedp.ListenBrowser(ctx, p.logger)
		if err != nil {
			return nil, err
		}
	}

	// collect errors
	var logMutex sync.Mutex
	var logErrors []string
	err = chromedp.Listen(ctx, func(ev any) {
		// log if available
		if p.logger != nil {
			p.logger(ev)
		}

		// check for errors, ignoring a missing favicon, which browsers request
		// for every page and which is no error of the page
		if ev, ok := ev.(*log.EventEntryAdded); ok {
			if ev.Entry.Level == log.EntryLevelError && !strings.HasSuffix(ev.Entry.URL, "/favicon.ico") {
				logMutex.Lock()
				logErrors = append(logErrors, fmt.Sprintf("%s (%s)", ev.Entry.Text, ev.Entry.URL))
				logMutex.Unlock()
			}
		}
	})
	if err != nil {
		return nil, err
	}

	// render pdf
	var buf []byte
	err = chromedp.Do(ctx,
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			if data == "" {
				return nil
			}
			_, err := cdp.Call(ctx, t, network.SetCookie, network.SetCookieParams{
				Name:     "pdfkit",
				Value:    data,
				URL:      p.addr,
				HTTPOnly: ptr(true),
			})
			return err
		}),
		chromedp.Navigate(url),
		chromedp.WaitReady("body"),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			_, err := chromedp.Evaluate[bool](awaitFonts, chromedp.EvalAwaitPromise)(ctx, t)
			return err
		}),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			res, err := cdp.Call(ctx, t, page.PrintToPDF, page.PrintToPDFParams{
				Landscape:           ptr(false),
				DisplayHeaderFooter: ptr(false),
				PrintBackground:     ptr(true),
				Scale:               1,
				PaperWidth:          8.27,  // A4 (210mm)
				PaperHeight:         11.69, // A4 (297mm)
				PreferCSSPageSize:   ptr(true),
			})
			buf = res.Data
			return err
		}),
	)
	if err != nil {
		return nil, err
	}

	// handle log errors
	logMutex.Lock()
	lines := logErrors
	logMutex.Unlock()
	if len(lines) > 0 {
		return nil, &LogError{Lines: lines}
	}

	// cancel context
	err = chromedp.Cancel(ctx)
	if err != nil {
		return nil, err
	}

	return buf, nil
}

func (p *Printer) handler(w http.ResponseWriter, r *http.Request) {
	// get data
	cookie, _ := r.Cookie("pdfkit")
	if cookie == nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// split data
	data := strings.Split(cookie.Value, ",")
	if len(data) != 2 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// get value
	value, ok := p.jobs.Load(data[0])
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// get job
	job := value.(*job)

	// check secret
	if data[1] != job.secret {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	// get path
	path := strings.Trim(r.URL.Path, "/")

	// write file if index
	if path == "" {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write(job.file)
		return
	}

	// get asset
	if job.assets == nil || job.assets[path] == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// write asset
	w.Header().Set("Content-Type", serve.MimeTypeByExtension(filepath.Ext(path), true))
	_, _ = w.Write(job.assets[path])
}

// Close will close the printer. It will wait for currently processing jobs to
// finish and cancels queued but not started jobs.
func (p *Printer) Close() error {
	// acquire mutex
	p.mutex.Lock()
	defer p.mutex.Unlock()

	// check queue
	if p.queue == nil {
		return ErrClosed
	}

	// ensure context cancel
	defer p.cancel()

	// close queue
	close(p.queue)

	// cancel jobs
	for job := range p.queue {
		job.error = ErrClosed
		close(job.done)
	}

	// await exit
	p.group.Wait()

	// clear queue
	p.queue = nil

	// stop server
	err1 := p.server.Stop()

	// close browser, killing it if it does not close in time
	err2 := bounded(p.timeout, func() error {
		return chromedp.Cancel(p.context)
	}, p.cancel)

	// check error
	if err1 != nil {
		return err1
	} else if err2 != nil {
		return err2
	}

	return nil
}

// bounded runs fn and returns its error. If fn does not return within the
// timeout, it calls stop, which must make fn return, and returns
// ErrBrowserTimeout once fn returned or a second has passed.
func bounded(timeout time.Duration, fn func() error, stop func()) error {
	// run function
	done := make(chan error, 1)
	go func() {
		done <- fn()
	}()

	// await function or timeout
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
	}

	// stop function and await it briefly
	stop()
	select {
	case <-done:
	case <-time.After(time.Second):
	}

	return ErrBrowserTimeout
}

func makeID() string {
	// read random ID
	id := make([]byte, 16)
	_, err := rand.Read(id)
	if err != nil {
		panic(err)
	}

	// return hex
	return hex.EncodeToString(id)
}

func ptr[T any](v T) *T {
	return &v
}
