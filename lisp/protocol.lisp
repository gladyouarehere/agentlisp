(in-package #:agentlisp)

;;; Keep missing fields distinct from explicit null, false, zero or [].
(defun rpc-param (params key type &optional (default nil optional-p))
  (multiple-value-bind (value present) (gethash key params)
    (cond ((not present)
           (if optional-p default (rpc-fail "INVALID_PARAMS" "Missing required field: ~A" key)))
          ((typep value type) value)
          (t (rpc-fail "INVALID_PARAMS" "Invalid type or value for field ~A" key)))))

(defun rpc-bool-param (params key)
  (eq :true (rpc-param params key '(member :true :false) :false)))

(defun rpc-timeout (params default)
  (rpc-param params "timeout_ms" '(integer 1 600000) default))

(defun rpc-meta-patch (server params)
  (let ((patch '()))
    (maphash
     (lambda (k v)
       (let ((key (cdr (assoc k '(("description" . :description) ("hints" . :hints)
                                  ("project_root" . :project-root) ("tags" . :tags))
                              :test #'equal))))
         (unless key (rpc-fail "INVALID_PARAMS" "Unknown metadata field: ~A" k))
         (if (eq key :tags)
             (unless (and (vectorp v) (not (stringp v)) (every #'stringp v))
               (rpc-fail "INVALID_PARAMS" "tags must be an array of strings"))
             (unless (stringp v) (rpc-fail "INVALID_PARAMS" "~A must be a string" k)))
         (setf patch (list* key v patch))))
     params)
    (apply #'server-update-meta server patch)))

(defun invoke-action (fn args)
  ;; Choose arity before calling. Retrying on PROGRAM-ERROR could execute a
  ;; mutating callback twice when it was the callback's *body* that failed.
  (multiple-value-bind (lambda-list unknown) (sb-introspect:function-lambda-list fn)
    (if (or unknown (loop for arg in lambda-list
                          until (member arg '(&aux &key))
                          thereis (not (eq arg '&optional))))
        (funcall fn args)
        (funcall fn))))

(defun route-request (server op params)
  "Return (VALUES result error shutdown-mode). Only the writer acts on shutdown,
  after successfully sending and flushing the reply."
  (when (server-stopping-p server) (rpc-fail "SHUTTING_DOWN" "Server is stopping"))
  (flet ((param (key type &optional (default nil optional-p))
           (if optional-p (rpc-param params key type default) (rpc-param params key type)))
         (guard (thunk timeout &key (on-host t) introspection)
           (multiple-value-bind (result error)
               (run-with-guard thunk :timeout-ms timeout :max-output-bytes (server-max-output-bytes server)
                               :dispatch (and on-host (server-dispatch server))
                               :serialize-mutex (and on-host (server-serialize-mutex server)))
             ;; Compiler diagnostics are their own field. Introspection success
             ;; returns just its kind-specific shape; retain partial I/O on error.
             (unless error
               (remhash "warnings" result)
               (when introspection
                 (dolist (k '("stdout" "stderr" "truncated")) (remhash k result))))
             (values result error))))
    (cond
      ((string= op "ping")
       (let ((m (server-metadata server)))
         (json-object "pong" :true "name" (gethash "name" m) "id" (gethash "id" m)
                      "pid" (gethash "pid" m) "uptime_sec" (server-uptime server))))
      ((string= op "info") (server-info server))
      ((string= op "eval")
       (safe-eval-code (param "code" 'string) :package (param "package" 'string "CL-USER")
                       :timeout-ms (rpc-timeout params 10000)
                       :print-length (param "print_length" '(integer 0 *) 100)
                       :print-level (param "print_level" '(integer 0 *) 12)
                       :max-output-bytes (param "max_output_bytes" '(integer 0 *) (server-max-output-bytes server))
                       :dispatch (server-dispatch server) :serialize-mutex (server-serialize-mutex server)))
      ((member op '("load_file" "compile_file") :test #'string=)
       (let ((path (param "path" 'string)) (notes (rpc-bool-param params "include_notes"))
             (force (rpc-bool-param params "force")))
         (guard (lambda () (if (string= op "load_file")
                               (load-file-op path :include-notes notes :force force)
                               (compile-file-op path :include-notes notes)))
                (rpc-timeout params 30000))))
      ((string= op "reload_system")
       (let ((system (param "system" 'string nil)) (force (rpc-bool-param params "force")))
         (guard (lambda () (reload-system-op :system system :force force :reload-fn (server-reload-fn server)))
                (rpc-timeout params 60000))))
      ((string= op "test")
       (let ((system (param "system" 'string nil)))
         (guard (lambda () (test-op :system system :test-fn (server-test-fn server))) (rpc-timeout params 120000))))
      ((string= op "introspect")
       (let ((kind (param "kind" 'string)) (sym (param "symbol" 'string nil))
             (package (param "package" 'string nil)) (code (param "code" 'string nil))
             (pattern (param "pattern" 'string "")) (limit (param "limit" '(integer 0 *) 100)))
         (guard (lambda () (introspect-op kind :symbol sym :package package :code code :pattern pattern :limit limit))
                10000 :on-host (member kind '("describe" "macroexpand" "macroexpand_1") :test #'string=)
                      :introspection t)))
      ((string= op "logs")
       (multiple-value-bind (entries latest dropped)
           (ringbuf-query (server-log-buffer server) :tail (param "tail" '(integer 0 5000) 100)
                          :since-seq (param "since_seq" '(integer 0 *) 0))
         (json-object "entries" entries "latest_seq" latest "dropped" dropped)))
      ((string= op "action")
       (let* ((name (param "name" 'string)) (args (param "args" 'hash-table (json-object)))
              (fn (or (server-action server name) (rpc-fail "UNKNOWN_ACTION" "Unknown action: ~A" name))))
         (guard (lambda () (json-object "name" name "values" (format-guard-values (multiple-value-list (invoke-action fn args)))))
                (rpc-timeout params 30000))))
      ((string= op "update_meta") (rpc-meta-patch server params))
      ((string= op "shutdown")
       (let ((exit (rpc-bool-param params "exit_process")))
         (values (json-object "stopping" :true "exit_process" (json-bool exit)) nil (if exit :exit :stop))))
      (t (rpc-fail "UNKNOWN_OP" "Unknown operation: ~A" op)))))

(defun wire-error (code message &optional (condition-type "AGENTLISP-PROTOCOL-ERROR"))
  (json-object "code" code "condition_type" condition-type "message" message
               "restarts" #() "backtrace" #() "details" (json-object)))

(defun encode-response (id duration result error)
  "Return LINE, DELIVERED-P. Enforce the limit on *escaped UTF-8 bytes*,
  not characters or the pre-serialization size of captured Lisp output."
  (labels ((encode (id result error)
             (let ((obj (json-object "v" *protocol-version* "id" id "duration_ms" duration
                                     "ok" (json-bool (null error)))))
               (when result (setf (gethash "result" obj) result))
               (when error (setf (gethash "error" obj) error))
               (multiple-value-bind (text clipped)
                   (guard-render (lambda (s) (json-encode-to-stream obj s)) +json-max-bytes+)
                 (unless clipped text)))))
    (let ((failure (wire-error "INVALID_JSON" "Encoded response exceeds 4 MiB")))
      (handler-case
          (let ((line (encode id result error)))
            (when line (return-from encode-response (values line t))))
        (serious-condition () (setf failure (wire-error "INTERNAL_ERROR" "Result is not a JSON value"))))
      ;; A request ID can itself use almost the entire frame budget.
      (values (or (encode id nil failure) (encode "" nil failure)) nil))))

(defun handle-json-line (server line)
  "Decode exactly one frame. A failure is an ordinary reply, never a debugger."
  (let ((id "") (start (get-internal-real-time)))
    (flet ((reply (result error &optional shutdown)
             (multiple-value-bind (line delivered)
                 (encode-response id (floor (* 1000 (- (get-internal-real-time) start)) internal-time-units-per-second)
                                  result error)
               (values line (and delivered shutdown)))))
      (handler-case
          (let ((request (json-decode line)))
            (unless (hash-table-p request) (rpc-fail "INVALID_PARAMS" "Request must be a JSON object"))
            (setf id (rpc-param request "id" 'string ""))
            (unless (eql (gethash "v" request) 1) (rpc-fail "UNSUPPORTED_VERSION" "Expected integer protocol version 1"))
            (multiple-value-bind (result error shutdown)
                (route-request server (rpc-param request "op" 'string)
                               (rpc-param request "params" 'hash-table (json-object)))
              (reply result error shutdown)))
        (agentlisp-json-error (c)
          (reply nil (wire-error "INVALID_JSON" (agentlisp-error-message c) "AGENTLISP-JSON-ERROR")))
        (agentlisp-protocol-error (c)
          (reply (protocol-error-result c) (wire-error (protocol-error-code c) (agentlisp-error-message c))))
        (serious-condition (c)
          ;; This is outside the operation's timed guard. Never run an arbitrary
          ;; condition reporter here (even its PRINT-OBJECT could block).
          (reply nil (wire-error "INTERNAL_ERROR" "Internal server failure"
                                 (symbol-name (class-name (class-of c))))))))))
