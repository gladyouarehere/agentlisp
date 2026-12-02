(in-package #:agentlisp-test)

;;; Real AF_UNIX clients, always confined to a fresh, short, private directory.
;;; No daemon, user runtime directory, CLI, or external test library required.
(defun call-with-wire-runtime (fn)
  (when (al:running-p) (error "Server tests need an image without a running agentlisp instance"))
  (let* ((name (sb-posix:mkdtemp "/tmp/al-srv-XXXXXX"))
         (root (sb-ext:parse-native-namestring name nil #P"/" :as-directory t)))
    (unwind-protect
         (sb-ext:with-timeout 15 (funcall fn root (concatenate 'string name "/run")))
      (unwind-protect (sb-ext:with-timeout 5 (al:stop :timeout 2))
        (uiop:delete-directory-tree root :validate (lambda (path) (equal (truename path) root)))))))

(defmacro with-wire-runtime ((root dir) &body forms)
  `(call-with-wire-runtime (lambda (,root ,dir) ,@forms)))

(defun call-with-wire-client (path fn)
  (let ((sock (make-instance 'sb-bsd-sockets:local-socket :type :stream)))
    (unwind-protect
         (progn (sb-bsd-sockets:socket-connect sock path)
                (funcall fn (sb-bsd-sockets:socket-make-stream
                             sock :input t :output t :element-type '(unsigned-byte 8)
                             :buffering :full :auto-close t :timeout 5)))
      (sb-bsd-sockets:socket-close sock :abort t))))

(defmacro with-wire-client ((stream path) &body forms)
  `(call-with-wire-client ,path (lambda (,stream) ,@forms)))

(defun wire-read-reply (stream)
  (let ((bytes (make-array 256 :element-type '(unsigned-byte 8) :adjustable t :fill-pointer 0)))
    (loop for b = (read-byte stream) until (= b 10) do
      (when (= (length bytes) 4194304) (error "Unterminated or oversized server response"))
      (vector-push-extend b bytes))
    (al::json-decode (sb-ext:octets-to-string bytes :external-format :utf-8))))

(defun wire-request-bytes (id op params)
  (sb-ext:string-to-octets (al::json-encode (al::json-object "v" 1 "id" id "op" op "params" params))
                           :external-format :utf-8))

(defun wire-send-request (stream id op params)
  (write-sequence (wire-request-bytes id op params) stream)
  (write-byte 10 stream) (finish-output stream))

(defun wire-success (stream id)
  (let ((r (wire-read-reply stream)))
    (assert-equal id (gethash "id" r))
    (unless (eq :true (gethash "ok" r)) (error "Unexpected wire error: ~A" (al::json-encode r)))
    (gethash "result" r)))

(defun wire-call (stream op &optional (params (al::json-object)))
  (wire-send-request stream op op params) (wire-success stream op))

(defun wire-mode (path) (logand #o777 (sb-posix:stat-mode (sb-posix:lstat path))))

(defun wire-start-thread (name function)
  ;; Propagate test failures through JOIN instead of entering a thread debugger.
  (sb-thread:make-thread (lambda () (handler-case (values t (funcall function))
                                      (serious-condition (c) (values nil c)))) :name name))

(defun wire-join (thread)
  (multiple-value-bind (ok result) (sb-thread:join-thread thread :timeout 5)
    (if ok result (error result))))

(defun wire-clean-thread (thread)
  (when (and thread (sb-thread:thread-alive-p thread))
    (sb-thread:terminate-thread thread)
    (sb-thread:join-thread thread :timeout 2 :default nil)))

(deftest server-publishes-ready-metadata-and-atomically-replaces-it
  (with-wire-runtime (root dir)
    (let* ((id (format nil "wire-probe-~D" (sb-posix:getpid)))
           (sock (format nil "~A/~A.sock" dir id)) (meta (format nil "~A/~A.json" dir id))
           (watching (sb-thread:make-semaphore))
           (watcher (wire-start-thread
                     "test registry observer"
                     (lambda ()
                       (sb-thread:signal-semaphore watching)
                       (loop repeat 1000 until (probe-file meta) do (sleep 0.003))
                       ;; A discoverer gets a complete sidecar and can connect
                       ;; immediately, without retrying chmod(), bind() or listen().
                       (let ((published (al::json-decode (uiop:read-file-string meta))))
                         (assert-equal id (gethash "id" published))
                         (assert-equal sock (gethash "socket" published))
                         (assert-equal #o700 (wire-mode dir))
                         (assert-equal (sb-posix:geteuid) (sb-posix:stat-uid (sb-posix:stat dir)))
                         (assert-equal #o600 (wire-mode meta)) (assert-equal #o600 (wire-mode sock))
                         (assert-true (sb-posix:s-issock (sb-posix:stat-mode (sb-posix:lstat sock))))
                         (with-wire-client (stream sock)
                           (assert-equal id (gethash "id" (wire-call stream "ping")))))))))
      (unwind-protect
           (progn
             (assert-true (sb-thread:wait-on-semaphore watching :timeout 3))
             (al:start :name " Wire / Probe " :socket-dir dir :description "before"
                       :project-root (namestring root) :tags '("initial"))
             (wire-join watcher)
             (assert-signals al:agentlisp-error (al:start :name "other" :socket-dir dir))
             (with-open-file (old meta :external-format :utf-8)
               (let ((inode (sb-posix:stat-ino (sb-posix:fstat (sb-sys:fd-stream-fd old)))))
                 (with-wire-client (s sock)
                   (wire-call s "update_meta" (al::json-object "description" "updated λ" "tags" #("live")))
                   (assert-equal "updated λ" (gethash "description" (wire-call s "info"))))
                 ;; Holding the old inode open distinguishes rename() from an
                 ;; in-place rewrite, without a timing-dependent read/write race.
                 (assert-equal "before" (gethash "description" (al::json-decode (uiop:slurp-stream-string old))))
                 (assert-true (/= inode (sb-posix:stat-ino (sb-posix:stat meta))))))
             (let ((new (al::json-decode (uiop:read-file-string meta :external-format :utf-8))))
               (assert-equal "updated λ" (gethash "description" new))
               (assert-equal '("live") (coerce (gethash "tags" new) 'list)))
             (assert-equal #o600 (wire-mode meta))
             (assert-true (not (probe-file (concatenate 'string meta ".tmp")))))
        (wire-clean-thread watcher)))))

(deftest server-binds-the-literal-utf8-socket-path
  (with-wire-runtime (root ascii-alias)
    (let* ((dir (concatenate 'string (sb-ext:native-namestring root) "Büro 水[dev]"))
           (id (format nil "unicode-~D" (sb-posix:getpid)))
           (path (format nil "~A/~A.sock" dir id)))
      (al:start :name "Unicode" :socket-dir dir)
      (assert-equal path (gethash "socket" (al:current-info)))
      ;; SBCL 2.6.9's default AF_UNIX address writer can truncate a UTF-8
      ;; address by using its character length. Check the kernel's literal
      ;; pathname and don't let the client's identical bug mask the server's.
      (assert-true (sb-posix:s-issock (sb-posix:stat-mode (sb-posix:lstat path))))
      (sb-posix:symlink dir ascii-alias)
      (unwind-protect
           (with-wire-client (s (format nil "~A/~A.sock" ascii-alias id))
             (assert-equal id (gethash "id" (wire-call s "ping"))))
        (sb-posix:unlink ascii-alias))
      (assert-true (al:stop))
      ;; Also rejects a leaked socket under a truncated byte name.
      (sb-posix:rmdir dir))))

(deftest server-persistent-utf8-connection-and-flushed-shutdown
  (with-wire-runtime (root dir)
    (let ((file (merge-pathnames "wire-fixture.lisp" root)))
      (with-open-file (f file :direction :output :if-exists :error :external-format :utf-8)
        (write-line "(write-string \"loaded λ\")" f))
      (al:start :name "persist" :socket-dir dir :test-fn (lambda () 3) :reload-fn (lambda () (princ "reload")))
      (al:register-action "echo" (lambda (args) (gethash "value" args)))
      (al:log-message :info "fixture log entry")
      (let* ((info (al:current-info)) (path (gethash "socket" info))
             (meta (format nil "~A/~A.json" dir (gethash "id" info))))
        (with-wire-client (s path)
          ;; Pipeline independent frames before reading either result.
          (wire-send-request s "λ-1" "ping" (al::json-object))
          (wire-send-request s "λ-2" "eval" (al::json-object "code" "(+ 20 22)"))
          (assert-equal (sb-posix:getpid) (gethash "pid" (wire-success s "λ-1")))
          (assert-equal "42" (aref (gethash "values" (wire-success s "λ-2")) 0))
          (let ((params (al::json-object "path" (namestring file))))
            (assert-equal :false (gethash "loaded" (wire-call s "compile_file" params)))
            (assert-equal "loaded λ" (gethash "stdout" (wire-call s "load_file" params))))
          (assert-true (not (probe-file (compile-file-pathname file))))
          (assert-equal "reload" (gethash "stdout" (wire-call s "reload_system")))
          (assert-equal :true (gethash "passed" (wire-call s "test")))
          (assert-equal 1 (length (gethash "threads" (wire-call s "introspect" (al::json-object "kind" "threads" "limit" 1)))))
          (assert-true (find "fixture log entry" (gethash "entries" (wire-call s "logs"))
                             :test #'equal :key (lambda (x) (gethash "message" x))))
          (assert-equal "\"é🚀\"" (aref (gethash "values" (wire-call s "action" (al::json-object
                                            "name" "echo" "args" (al::json-object "value" "é🚀")))) 0))
          (let ((r (wire-call s "shutdown")))
            (assert-equal :true (gethash "stopping" r)) (assert-equal :false (gethash "exit_process" r))))
        (al:wait)
        (assert-true (not (al:running-p)))
        (assert-true (not (probe-file path))) (assert-true (not (probe-file meta)))))))

(defun wire-send-padded-ping (s size)
  ;; An otherwise *valid* JSON object plus exactly N ASCII whitespace bytes.
  (let ((head (wire-request-bytes "boundary" "ping" (al::json-object)))
        (spaces (make-array 16384 :element-type '(unsigned-byte 8) :initial-element 32)))
    (write-sequence head s)
    (loop with remaining = (- size (length head)) for n = (min remaining (length spaces))
          while (plusp n) do (write-sequence spaces s :end n) (decf remaining n))
    (write-byte 10 s) (finish-output s)))

(deftest server-bounded-frames-disconnect-and-recovery
  (with-wire-runtime (root dir)
    (declare (ignore root))
    (al:start :name "frames" :socket-dir dir :max-connections 1 :description "unchanged")
    (let ((path (gethash "socket" (al:current-info))))
      (with-wire-client (s path)
        (wire-send-padded-ping s 4194304)
        (assert-equal :true (gethash "pong" (wire-success s "boundary"))))
      (dolist (bad '(:oversize :utf8))
        (with-wire-client (s path)
          (ecase bad
            (:oversize (wire-send-padded-ping s 4194305))
            (:utf8 ;; Valid JSON otherwise; replacing the malformed byte with U+FFFD is not allowed.
             (write-sequence (sb-ext:string-to-octets "{\"v\":1,\"op\":\"ping\",\"id\":\"" :external-format :utf-8) s)
             (dolist (byte '(255 34 125 10)) (write-byte byte s)) (finish-output s)))
          (let ((r (wire-read-reply s)))
            (assert-equal :false (gethash "ok" r))
            (assert-equal "INVALID_JSON" (gethash "code" (gethash "error" r)))
            (let ((msg (gethash "message" (gethash "error" r))))
              (assert-true (search (ecase bad (:oversize "4 MiB") (:utf8 "UTF-8")) msg))))
          (assert-true (al:running-p))))
      ;; Drop a partial frame; even complete JSON without its terminating LF
      ;; is not a request. With one connection slot, the final ping also tests
      ;; that both abandoned workers released capacity.
      (dolist (complete '(nil t))
        (with-wire-client (s path)
          (let ((frame (wire-request-bytes "abandoned" "update_meta" (al::json-object "description" "invalid"))))
            (write-sequence frame s :end (if complete (length frame) 4)) (finish-output s))))
      (with-wire-client (s path)
        (assert-equal :true (gethash "pong" (wire-call s "ping")))
        (assert-equal "unchanged" (gethash "description" (wire-call s "info")))))))

(deftest server-capacity-applies-backpressure
  (with-wire-runtime (root dir)
    (declare (ignore root))
    (al:start :name "slots" :socket-dir dir :max-connections 1)
    (let ((path (gethash "socket" (al:current-info))))
      (with-wire-client (a path)
        (wire-call a "ping") ;; A is accepted and occupies the only slot.
        (with-wire-client (b path)
          (wire-send-request b "queued" "ping" (al::json-object))
          (assert-true (not (sb-sys:wait-until-fd-usable (sb-sys:fd-stream-fd b) :input 0.1 nil)))
          (wire-call a "ping") ;; A can still use its persistent connection.
          (close a)
          (assert-equal :true (gethash "pong" (wire-success b "queued"))))))))

(defun call-with-wire-clients (path n fn)
  (labels ((open-next (n streams)
             (if (zerop n) (funcall fn (reverse streams))
                 (with-wire-client (s path) (open-next (1- n) (cons s streams))))))
    (open-next n nil)))

(defvar *wire-test-callback* nil) ; visible to guarded eval workers, not a dynamic binding in their caller

(deftest server-twelve-concurrent-evals-with-and-without-serialization
  (dolist (serial '(t nil))
    (with-wire-runtime (root dir)
      (declare (ignore root))
      (let* ((n 12) (entered (sb-thread:make-semaphore)) (release (sb-thread:make-semaphore))
             (lock (sb-thread:make-mutex)) (active 0) (peak 0) (old *wire-test-callback*))
        (unwind-protect
             (progn
               (setf *wire-test-callback*
                     (lambda (i)
                       (sb-thread:with-mutex (lock) (incf active) (setf peak (max peak active)))
                       (unwind-protect
                            (progn (sb-thread:signal-semaphore entered)
                                   (unless (sb-thread:wait-on-semaphore release :timeout 5) (error "eval gate timed out"))
                                   (+ 100 i))
                         (sb-thread:with-mutex (lock) (decf active)))))
               (al:start :name "parallel" :socket-dir dir :serialize serial :max-connections n)
               (call-with-wire-clients
                (gethash "socket" (al:current-info)) n
                (lambda (streams)
                  ;; All twelve independent clients have outstanding requests;
                  ;; do not serialize them by waiting for a reply as we write.
                  (loop for s in streams for i from 0 do
                    (wire-send-request s (write-to-string i) "eval" (al::json-object "timeout_ms" 8000
                      "code" (format nil "(funcall agentlisp-test::*wire-test-callback* ~D)" i))))
                  (assert-true (sb-thread:wait-on-semaphore entered :n (if serial 1 n) :timeout 4))
                  (when serial (assert-true (not (sb-thread:wait-on-semaphore entered :timeout 0.1))))
                  (sb-thread:signal-semaphore release n)
                  (loop for s in streams for i from 0 do
                    (assert-equal (write-to-string (+ i 100))
                                  (aref (gethash "values" (wire-success s (write-to-string i))) 0)))))
               (assert-equal (if serial 1 n) peak) (assert-equal 0 active))
          (sb-thread:signal-semaphore release n) (setf *wire-test-callback* old))))))

(defun check-wire-stop (save-p)
  (with-wire-runtime (root dir)
    (declare (ignore root))
    (let* ((entered (sb-thread:make-semaphore)) (unwound (sb-thread:make-semaphore))
           (waiting (sb-thread:make-semaphore)) (before (sb-thread:list-all-threads))
           (old *wire-test-callback*) waiter)
      (unwind-protect
           (progn
             (setf *wire-test-callback*
                   (lambda () (unwind-protect (progn (sb-thread:signal-semaphore entered) (sleep 20))
                                (sb-thread:signal-semaphore unwound))))
             (al:start :name "restart" :socket-dir dir)
             (let* ((info (al:current-info)) (sock (gethash "socket" info))
                    (meta (format nil "~A/~A.json" dir (gethash "id" info))))
               (setf waiter (wire-start-thread "test detached waiter"
                             (lambda () (sb-thread:signal-semaphore waiting) (al:wait))))
               (assert-true (sb-thread:wait-on-semaphore waiting :timeout 2))
               (assert-equal 1 (count 'al::server-save-hook sb-ext:*save-hooks*))
               (assert-equal 1 (count 'al::server-exit-hook sb-ext:*exit-hooks*))
               (with-wire-client (idle sock)
                 (wire-call idle "ping")
                 (with-wire-client (busy sock)
                   (wire-send-request busy "pending" "eval" (al::json-object
                     "code" "(funcall agentlisp-test::*wire-test-callback*)" "timeout_ms" 30000))
                   (assert-true (sb-thread:wait-on-semaphore entered :timeout 3))
                   (assert-true (sb-thread:thread-alive-p waiter)) ; WAIT must not return before shutdown.
                   (if save-p
                       ;; Call ONLY our hook, never unrelated hooks in this image.
                       (funcall (find 'al::server-save-hook sb-ext:*save-hooks*))
                       (assert-true (al:stop :timeout 2)))
                   (assert-true (sb-thread:wait-on-semaphore unwound :timeout 1))))
               (wire-join waiter)
               (assert-true (not (al:running-p)))
               (assert-true (not (probe-file meta))) (assert-true (not (probe-file sock)))
               (assert-true (not (al:stop)))
               ;; Ignore unrelated SBCL service threads started lazily (e.g.
               ;; timers); *all* acceptors, workers and helper threads must go.
               (assert-true (notany (lambda (th) (uiop:string-prefix-p "agentlisp-" (or (sb-thread:thread-name th) "")))
                                    (set-difference (sb-thread:list-all-threads) before)))
               (al:start :name "restart" :socket-dir dir)
               (with-wire-client (s sock) (assert-equal :true (gethash "pong" (wire-call s "ping"))))))
        (wire-clean-thread waiter) (setf *wire-test-callback* old)))))

(deftest server-stop-unwinds-client-threads-and-restarts (check-wire-stop nil))
(deftest server-save-hook-unwinds-client-threads-and-restarts (check-wire-stop t))
