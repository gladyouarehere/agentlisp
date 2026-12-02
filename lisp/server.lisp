(in-package #:agentlisp)

(defvar *current-server* nil)
(defvar *lifecycle-lock* (sb-thread:make-mutex :name "agentlisp lifecycle"))
(defvar *lifecycle-changed* (sb-thread:make-waitqueue :name "agentlisp cleanup"))
;; A save/exit hook can arrive between unpublishing a server and the very
;; last instruction of its acceptor. Keep that thread joinable across the gap.
(defvar *retiring-acceptor* nil)
(defvar *acceptor-join-lock* (sb-thread:make-mutex :name "agentlisp acceptor join"))
(defvar *connection-server* nil) ; dynamic, only in agentlisp-owned workers

(defstruct (connection (:constructor make-connection (socket)))
  socket thread executing-p finished-p)

(defun active-server ()
  (sb-thread:with-mutex (*lifecycle-lock*) *current-server*))

(defun require-server ()
  (or (active-server) (error 'agentlisp-error :message "No agentlisp server is running")))

(defun running-p ()
  (let ((s (active-server))) (and s (not (server-stopping-p s)))))

(defun current-info ()
  (let ((s (active-server))) (when s (server-info s))))

(defun update-meta (&rest keys &key description hints tags project-root)
  (declare (ignore description hints tags project-root))
  (apply #'server-update-meta (require-server) keys))

(defun register-action (name fn &key (description ""))
  (server-put-action (require-server) name fn description))

(defun unregister-action (name)
  (let ((s (require-server)))
    (sb-thread:with-mutex ((server-lock s)) (remhash name (server-actions s)))))

(defun log-message (level format-control &rest args)
  (let ((s (active-server)))
    (when s (ringbuf-push (server-log-buffer s) level "app" (apply #'format nil format-control args)))))

(defun clear-logs ()
  (let ((s (active-server))) (when s (ringbuf-clear (server-log-buffer s)))))

(defun bind-local-socket (socket path)
  ;; SBCL 2.6.9's local-socket MAKE-SOCKADDR-FOR copies LENGTH(path)
  ;; *bytes* of the encoded filename. On a multibyte path that silently
  ;; binds a DIFFERENT inode (usually a truncated suffix)! Use its generated
  ;; native sockaddr layout and bind wrapper, but copy the UTF-8 bytes in full.
  (let ((bytes (sb-ext:string-to-octets path :external-format :utf-8 :null-terminate t)))
    (if (= (length bytes) (1+ (length path)))
        (sb-bsd-sockets:socket-bind socket path)
        (multiple-value-bind (addr size) (sb-bsd-sockets::make-sockaddr-for socket nil "/")
          (unwind-protect
               (let* ((base (sb-alien:alien-sap addr))
                      (dest (sb-alien:alien-sap (sb-alien:addr
                              (sb-alien:deref (sb-alien:slot addr 'sb-bsd-sockets-internal::path) 0)))))
                 (unless (<= (length bytes) (- size (sb-sys:sap- dest base)))
                   (error 'agentlisp-error :message "UNIX_PATH_MAX exceeded for this platform"))
                 (loop for i from 0 for byte across bytes do (setf (sb-sys:sap-ref-8 dest i) byte))
                 (when (minusp (sb-bsd-sockets-internal::bind (sb-bsd-sockets:socket-file-descriptor socket) base size))
                   (sb-bsd-sockets:socket-error "bind")))
            (sb-bsd-sockets::free-sockaddr-for socket addr))))))

(defun shutdown-socket (socket)
  ;; On Linux, close alone need not wake accept/read already executing in
  ;; another thread. Shutdown first; the descriptor owner closes after wakeup.
  (when socket (ignore-errors (sb-bsd-sockets:socket-shutdown socket :direction :io))))

(defun request-server-stop (s &optional mode)
  ;; Serialize publication and unlink: an already-in-flight update cannot put
  ;; the .json back after STOP. Ping never acquires the metadata writer lock.
  (sb-thread:with-mutex ((server-meta-lock s))
    (sb-thread:with-mutex ((server-lock s))
      (when (eq mode :exit) (setf (server-exit-requested-p s) t))
      (unless (server-stop-requested-p s)
        (sb-sys:without-interrupts
          (setf (server-stop-requested-p s) t)
          (unwind-protect
               (handler-case
                   (cleanup-registry-files (and (server-socket-owned-p s) (server-socket-path s))
                                           (and (server-metadata-owned-p s) (server-meta-path s)))
                 (error (c) (setf (server-cleanup-error s) c)))
            (shutdown-socket (server-listener s))
            (dolist (c (server-workers s))
              (unless (connection-finished-p c) (shutdown-socket (connection-socket c))))
            (sb-thread:condition-broadcast (server-capacity s)))))))
  t)

(defun read-wire-frame (stream)
  "Return (VALUES line status) where STATUS is :LINE, :OVERSIZE, :BAD-UTF8, or :EOF."
  (let ((buf (make-array 512 :element-type '(unsigned-byte 8) :adjustable t :fill-pointer 0)))
    (loop for byte = (read-byte stream nil nil) do
      (cond ((null byte) (return (values nil :eof))) ; do not execute an unterminated partial request
            ((= byte 10)
             (return (handler-case (values (sb-ext:octets-to-string buf :external-format :utf-8) :line)
                       (sb-int:character-decoding-error () (values "" :bad-utf8)))))
            ((= (length buf) +json-max-bytes+) (return (values "" :oversize)))
            (t (vector-push-extend byte buf))))))

(defun frame-error-response (message)
  (values (nth-value 0 (encode-response "" 0 nil (wire-error "INVALID_JSON" message "AGENTLISP-JSON-ERROR")))
          nil))

(defun serve-requests (s c)
  (let ((io (sb-bsd-sockets:socket-make-stream (connection-socket c) :input t :output t
                                               :element-type '(unsigned-byte 8) :buffering :full)))
    (loop
      (multiple-value-bind (line status) (read-wire-frame io)
        (when (eq status :eof) (return))
        (sb-thread:with-mutex ((server-lock s))
          (when (server-stop-requested-p s) (return))
          (setf (connection-executing-p c) t))
        (multiple-value-bind (response mode)
            (unwind-protect
                 (case status
                   (:oversize (frame-error-response "Request frame exceeds the 4 MiB limit"))
                   (:bad-utf8 (frame-error-response "Request frame is not valid UTF-8"))
                   (otherwise (handle-json-line s line)))
              (sb-thread:with-mutex ((server-lock s)) (setf (connection-executing-p c) nil)))
          (write-sequence (sb-ext:string-to-octets response :external-format :utf-8) io)
          (write-byte 10 io)
          (finish-output io)
          (cond (mode (request-server-stop s mode) (return))
                ((eq status :oversize) (return))))))))

(defun serve-connection (s c)
  (let ((*connection-server* s))
    (sb-sys:without-interrupts
      (unwind-protect
           (sb-sys:with-local-interrupts
             ;; Startup gate: the acceptor installs the record and thread handle
             ;; under this mutex BEFORE this worker can use or retire its socket.
             (unless (server-stopping-p s)
               (handler-case (serve-requests s c)
                 (stream-error () nil) (sb-bsd-sockets:socket-error () nil)
                 (error (e) (ringbuf-push (server-log-buffer s) "error" "app" (princ-to-string e))))))
        (sb-thread:with-mutex ((server-lock s))
          ;; Serialize close with shutdown, never operate on a recycled fd.
          (ignore-errors (sb-bsd-sockets:socket-close (connection-socket c) :abort t))
          (setf (connection-finished-p c) t)
          (sb-thread:condition-notify (server-capacity s))))))
  (values))

(defun wait-for-capacity (s)
  ;; Only the acceptor removes worker records, after joining their threads.
  ;; An idle client consumes a slot; additional clients wait in listen's
  ;; backlog rather than being accepted and immediately disconnected.
  (loop
    (let ((finished
            (sb-thread:with-mutex ((server-lock s))
              (cond ((server-stop-requested-p s) (return-from wait-for-capacity nil))
                    ((find-if #'connection-finished-p (server-workers s)))
                    ((< (length (server-workers s)) (server-max-connections s))
                     (return-from wait-for-capacity t))
                    (t (sb-thread:condition-wait (server-capacity s) (server-lock s)) nil)))))
      (when finished
        (sb-thread:join-thread (connection-thread finished) :default nil)
        (sb-thread:with-mutex ((server-lock s))
          (setf (server-workers s) (delete finished (server-workers s))))))))

(defun admit-connection (s socket)
  (let ((c (make-connection socket)) (admitted nil))
    (sb-thread:with-mutex ((server-lock s))
      (unwind-protect
           (unless (server-stop-requested-p s)
             (push c (server-workers s))
             (setf (connection-thread c)
                   (sb-thread:make-thread (lambda () (serve-connection s c))
                      :name (format nil "agentlisp-conn-~D" (incf (server-next-connection s))))
                   admitted t))
        (unless admitted
          (setf (server-workers s) (delete c (server-workers s)))
          (sb-bsd-sockets:socket-close socket :abort t))))))

(defun finalize-server (s)
  ;; The acceptor is also the generation-specific cleanup helper. No extra
  ;; shutdown thread can escape tracking at save time. No other thread admits
  ;; clients or reaps workers once we have left the accept loop.
  (request-server-stop s)
  (let ((workers (sb-thread:with-mutex ((server-lock s)) (copy-list (server-workers s)))))
    (dolist (c workers)
      (when (sb-thread:with-mutex ((server-lock s)) (connection-executing-p c))
        ;; Socket shutdown wakes I/O, not a long guarded eval or a worker
        ;; waiting for host dispatch. Unwind *only* our own worker. The guard's
        ;; unwind-protect invalidates queued UI work; never kill host/UI threads.
        (ignore-errors (sb-thread:terminate-thread (connection-thread c)))))
    (dolist (c workers) (sb-thread:join-thread (connection-thread c) :default nil))
    (sb-thread:with-mutex ((server-lock s)) (setf (server-workers s) nil)))
  (ignore-errors (sb-bsd-sockets:socket-close (server-listener s) :abort t))
  (when (server-capture-installed-p s)
    (handler-case (uninstall-output-capture) (error (c) (setf (server-cleanup-error s) c))))
  (sb-thread:with-mutex (*lifecycle-lock*)
    (setf (server-cleaned-p s) t)
    (when (eq *current-server* s)
      (setf *current-server* nil *retiring-acceptor* (server-acceptor s)))
    (sb-thread:condition-broadcast *lifecycle-changed*))
  (when (server-exit-requested-p s) (sb-ext:exit :code 0))
  (values))

(defun accept-connections (s)
  (unwind-protect
       (handler-case
           (loop while (wait-for-capacity s)
                 do (handler-case
                        (let ((socket (sb-bsd-sockets:socket-accept (server-listener s))))
                          (when socket (admit-connection s socket)))
                      (sb-bsd-sockets:interrupted-error () nil)))
         (error (c) (unless (server-stopping-p s)
                      (ringbuf-push (server-log-buffer s) "error" "app" (princ-to-string c)))))
    (finalize-server s)))

(defun start (&key (name "lisp") (description "") (project-root nil root-p) (hints "") tags
                   test-fn reload-fn actions dispatch socket-dir capture-output (serialize t)
                   (max-connections 16) (max-output-bytes 262144))
  "Start one local server in this image. Starting twice is an error. ACTIONS
is a list of (name function [description]) records. Omit PROJECT-ROOT to
search for .git or an .asd above cwd; pass NIL explicitly to publish an empty root."
  (check-type name string)
  (check-type max-connections (integer 1 *))
  (check-type max-output-bytes (integer 0 *))
  (sb-thread:with-mutex (*lifecycle-lock*)
    (when *current-server* (error 'agentlisp-error :message "An agentlisp server already exists; stop it first"))
    (let ((dir (ensure-runtime-dir (runtime-directory-name socket-dir))))
      (multiple-value-bind (id sock-path meta-path) (registry-paths dir name (sb-posix:getpid))
        (let* ((root (if root-p project-root (detect-project-root (sb-posix:getcwd))))
               (s (%make-server :socket-path sock-path :meta-path meta-path
                       :metadata (make-server-metadata id sock-path name description root hints tags dispatch)
                       :test-fn (and test-fn (coerce test-fn 'function))
                       :reload-fn (and reload-fn (coerce reload-fn 'function))
                       :dispatch (and dispatch (coerce dispatch 'function)) :capture-output-p capture-output
                       :serialize-mutex (and serialize (sb-thread:make-mutex :name "agentlisp evaluation"))
                       :max-connections max-connections :max-output-bytes max-output-bytes))
               (gate (sb-thread:make-semaphore :name "agentlisp startup")) (published nil))
          (dolist (entry actions)
            (destructuring-bind (n fn &optional (doc "")) entry (server-put-action s n fn doc)))
          (sb-sys:without-interrupts
            (unwind-protect
                 (progn
                   (let ((listener (setf (server-listener s) (make-instance 'sb-bsd-sockets:local-socket :type :stream))))
                     ;; Linux derives the initial pathname mode from the socket
                     ;; inode and umask. Do not change the embedding process's umask.
                     #+linux (sb-posix:fchmod (sb-bsd-sockets:socket-file-descriptor listener) #o600)
                     (bind-local-socket listener sock-path)
                     (setf (server-socket-owned-p s) t)
                     (sb-posix:chmod sock-path #o600)
                     (sb-bsd-sockets:socket-listen listener 32))
                   (when (lstat-if-present meta-path)
                     (error 'agentlisp-error :message (format nil "Registry entry already exists: ~A" meta-path)))
                   (setf (server-acceptor s)
                         (sb-thread:make-thread
                          (lambda () (sb-thread:wait-on-semaphore gate) (when published (accept-connections s)))
                          :name "agentlisp-acceptor"))
                   (write-metadata-atomic meta-path (server-metadata s))
                   (setf (server-metadata-owned-p s) t)
                   (when capture-output
                     (install-output-capture (server-log-buffer s)) (setf (server-capture-installed-p s) t))
                   (setf *current-server* s published t))
              (when (server-acceptor s) (sb-thread:signal-semaphore gate))
              (unless published
                ;; Even failure *after* creating the acceptor must join it.
                ;; Its startup gate bypasses the normal (published) stop path.
                (when (server-acceptor s) (sb-thread:join-thread (server-acceptor s) :default nil))
                (when (server-capture-installed-p s) (uninstall-output-capture))
                (when (server-listener s) (sb-bsd-sockets:socket-close (server-listener s) :abort t))
                (cleanup-registry-files (and (server-socket-owned-p s) sock-path)
                                        (and (server-metadata-owned-p s) meta-path)))))
          s)))))

(defun remaining-seconds (deadline)
  (when deadline (max 0 (/ (- deadline (get-internal-real-time)) internal-time-units-per-second))))

(defun stop-timed-out ()
  (error 'agentlisp-error :message "Timed out waiting for agentlisp cleanup; it is still stopping"))

(defun await-server-end (s acceptor deadline)
  ;; The absolute deadline covers the entire group, not N workers times the
  ;; timeout. If it expires, the acceptor continues cleanup; WAIT and another
  ;; STOP still observe that generation until every worker has really gone.
  (when (and acceptor (not (eq acceptor sb-thread:*current-thread*)))
    (when s
      (sb-thread:with-mutex (*lifecycle-lock*)
        (loop until (server-cleaned-p s)
              do (unless (sb-thread:condition-wait *lifecycle-changed* *lifecycle-lock*
                                                   :timeout (remaining-seconds deadline))
                   (stop-timed-out)))))
    (unless (sb-thread:with-mutex (*acceptor-join-lock* :timeout (remaining-seconds deadline))
              (multiple-value-bind (value reason)
                  (sb-thread:join-thread acceptor :default nil :timeout (remaining-seconds deadline))
                (declare (ignore value)) (not (eq reason :timeout))))
      (stop-timed-out))
    (sb-thread:with-mutex (*lifecycle-lock*)
      (when (eq *retiring-acceptor* acceptor) (setf *retiring-acceptor* nil))))
  (when (and s (server-cleanup-error s)) (error (server-cleanup-error s))))

(defun lifecycle-target ()
  (sb-thread:with-mutex (*lifecycle-lock*)
    (values *current-server* (if *current-server* (server-acceptor *current-server*) *retiring-acceptor*))))

(defun stop (&key (timeout 5))
  "Stop this image's server, returning NIL if already stopped. TIMEOUT is a
single budget in seconds. On expiry cleanup continues and an error is signalled."
  (check-type timeout (real 0 *))
  (let ((deadline (+ (get-internal-real-time) (ceiling (* timeout internal-time-units-per-second)))))
    (multiple-value-bind (s acceptor) (lifecycle-target)
      (when s (request-server-stop s))
      ;; A callback executing in this server may request its own shutdown, but
      ;; cannot synchronously join itself. The acceptor performs that cleanup.
      (unless (and s (eq *connection-server* s)) (await-server-end s acceptor deadline))
      (not (null s)))))

(defun wait ()
  "Wait through cleanup of the current generation. SBCL retains its normal
SIGTERM/exit handling; a foreground interactive interrupt stops the server."
  (multiple-value-bind (s acceptor) (lifecycle-target)
    (when (and s (eq *connection-server* s))
      (error 'agentlisp-error :message "A connection worker cannot wait for itself"))
    (handler-case (await-server-end s acceptor nil) (sb-sys:interactive-interrupt () (stop))))
  (values))

(defun server-exit-hook ()
  ;; An acceptor doing SHUTDOWN :EXIT has already cleared *CURRENT-SERVER*.
  ;; SBCL may run exit hooks again while terminating the main thread: joining
  ;; that same exiting acceptor from a hook creates a circular two-second wait.
  (ignore-errors (when (active-server) (stop :timeout 2))))
(defun server-save-hook () (ignore-errors (stop :timeout 5)))
(pushnew 'server-exit-hook sb-ext:*exit-hooks*)
(pushnew 'server-save-hook sb-ext:*save-hooks*)
