(in-package #:agentlisp)

;;;; Per-request streams. Never build an unbounded string and slice it afterwards.

(defconstant +guard-output-ceiling+ 4194304) ; wire limit, even for an oversized option

(defclass guard-stream (sb-gray:fundamental-character-output-stream)
  ((limit :initarg :limit :reader guard-stream-limit)
   (buffer :initform (make-array 64 :element-type 'character :adjustable t :fill-pointer 0)
           :reader guard-buffer)
   (bytes :initform 0 :accessor guard-stream-bytes)
   (column :initform 0 :accessor guard-column)
   (clipped :initform nil :accessor guard-clipped-p)
   ;; A caller may snapshot partial output while its dispatched thunk is unwinding.
   (lock :initform (sb-thread:make-mutex :name "agentlisp capture") :reader guard-stream-lock)))

(defun guard-put-char (s char)
  ;; Called with the stream lock. Keep a UTF-8 prefix, never half a code point.
  ;; Lisp can manufacture surrogate characters; replace these non-scalars at the boundary.
  (unless (guard-clipped-p s)
    (let* ((n (char-code char))
           (width (cond ((< n #x80) 1) ((< n #x800) 2) ((< n #x10000) 3) (t 4))))
      (cond ((> (+ (guard-stream-bytes s) width) (guard-stream-limit s))
             (setf (guard-clipped-p s) t))
            (t (vector-push-extend (if (<= #xd800 n #xdfff) (code-char #xfffd) char)
                                   (guard-buffer s))
               (incf (guard-stream-bytes s) width)
               (if (char= char #\Newline) (setf (guard-column s) 0) (incf (guard-column s))))))))

(defmethod sb-gray:stream-write-char ((s guard-stream) char)
  (sb-thread:with-mutex ((guard-stream-lock s)) (guard-put-char s char))
  char)

(defmethod sb-gray:stream-write-string ((s guard-stream) string &optional (start 0) end)
  (sb-thread:with-mutex ((guard-stream-lock s))
    (loop for i from start below (or end (length string))
          until (guard-clipped-p s) do (guard-put-char s (char string i))))
  string)

(defmethod sb-gray:stream-line-column ((s guard-stream))
  (sb-thread:with-mutex ((guard-stream-lock s))
    (unless (guard-clipped-p s) (guard-column s))))

(defun guard-stream-snapshot (s)
  (sb-thread:with-mutex ((guard-stream-lock s))
    (values (subseq (guard-buffer s) 0) (guard-clipped-p s) (guard-stream-bytes s))))

(defstruct (guard-capture (:constructor %make-guard-capture))
  limit stdout stderr (lock (sb-thread:make-mutex :name "agentlisp diagnostics"))
  (warnings nil) (warning-count 0) (truncated nil))

(defun make-guard-capture (limit)
  (%make-guard-capture :limit limit :stdout (make-instance 'guard-stream :limit limit)
                       :stderr (make-instance 'guard-stream :limit limit)))

(defvar *guard-capture* nil)
(defvar *guard-partial-result* nil "A running operation can publish its partial result here.")
(defvar *guard-reader-stream* nil)
(defvar *guard-reader-source* nil)
(defvar *guard-muffle-warnings* nil)

(defun guard-mark-truncated ()
  (when *guard-capture*
    (sb-thread:with-mutex ((guard-capture-lock *guard-capture*))
      (setf (guard-capture-truncated *guard-capture*) t))))

(defun guard-render (writer limit)
  (let ((s (make-instance 'guard-stream :limit limit))
        (*print-circle* t) (*print-readably* nil) (*print-pretty* nil))
    (funcall writer s)
    (guard-stream-snapshot s)))

(defun guard-output-string (writer &key limit)
  "Call WRITER on a bounded character stream. Return its UTF-8 prefix, marking the
current request truncated if necessary. LIMIT can further lower the request cap.
The secondary value is the number of retained UTF-8 bytes."
  (let ((cap (if *guard-capture* (guard-capture-limit *guard-capture*) 262144)))
    (multiple-value-bind (text clipped bytes) (guard-render writer (min cap (or limit cap)))
      (when clipped (guard-mark-truncated))
      (values text bytes))))

(defun format-guard-values (items)
  "Format MULTIPLE-VALUE-LIST for eval, test, and action inside the same guard."
  (let ((out (make-array 0 :adjustable t :fill-pointer 0))
        ;; A large number of individually bounded values must not grow without bound.
        (remaining +guard-output-ceiling+))
    (dolist (item items (coerce out 'simple-vector))
      (when (< remaining 3) (guard-mark-truncated) (return (coerce out 'simple-vector)))
      (multiple-value-bind (text bytes)
          (guard-output-string (lambda (s) (prin1 item s)) :limit (- remaining 3))
        (vector-push-extend text out)
        (decf remaining (+ bytes 3))))))

;;;; Conditions are inspected before unwinding, without trusting user printers.

(defun try-guard-report (thunk fallback)
  (block report
    (flet ((give-up (condition &optional hook)
             (declare (ignore hook))
             ;; Do not swallow a deadline while attempting to report another condition.
             (if (typep condition 'sb-ext:timeout) (error condition) (return-from report fallback))))
      (let ((*debugger-hook* #'give-up) (sb-ext:*invoke-debugger-hook* #'give-up)
            (*print-length* 20) (*print-level* 5))
        (handler-bind ((serious-condition #'give-up)) (funcall thunk))))))

(defun guard-condition-message (condition)
  (try-guard-report (lambda () (guard-render (lambda (s) (princ condition s)) 2048))
                    "Condition message unavailable"))

(defun guard-backtrace ()
  (try-guard-report
   (lambda ()
     ;; Don't print arbitrary live frame arguments (possibly the very object whose
     ;; printer failed); function names still identify the call site and its callers.
     (coerce (loop for frame in (sb-debug:list-backtrace :count 40 :argument-limit 0)
                   for n from 0 collect
                     (guard-render (lambda (s) (format s "~D: ~S" n frame)) 512))
             'vector))
   #("Backtrace unavailable")))

(defun guard-restart-names (condition)
  (try-guard-report
   (lambda () (coerce (loop for restart in (compute-restarts condition) repeat 64
                            for name = (restart-name restart) when name collect (symbol-name name))
                      'vector))
   #()))

(defun guard-read-details ()
  (let ((position (file-position *guard-reader-stream*)))
    (if (typep position '(integer 0 *))
        (json-object "position" position "line" (1+ (count #\Newline *guard-reader-source*
                                                           :end (min position (length *guard-reader-source*)))))
        (json-object))))

(defun guard-error (condition default-code)
  (let* ((protocol-p (and (not (string= default-code "DISPATCH_ERROR"))
                          (typep condition 'agentlisp-protocol-error)))
         (read-p (and *guard-reader-stream* (typep condition '(or reader-error end-of-file))))
         (code (cond ((and protocol-p (slot-boundp condition 'code) (stringp (protocol-error-code condition)))
                      (protocol-error-code condition))
                     (read-p "READ_ERROR") (t default-code))))
    (json-object "code" code
                 "condition_type" (symbol-name (class-name (class-of condition)))
                 "message" (guard-condition-message condition)
                 "restarts" (guard-restart-names condition) "backtrace" (guard-backtrace)
                 "details" (if read-p (try-guard-report #'guard-read-details (json-object))
                               (json-object)))))

(defun guard-timeout-error ()
  ;; Never run user condition or frame printers after a timeout has already fired.
  (json-object "code" "TIMEOUT" "condition_type" "TIMEOUT" "message" "Request deadline exceeded"
               "restarts" #() "backtrace" #() "details" (json-object)))

(defun guard-note-warning (condition)
  (let* ((capture *guard-capture*)
         ;; Cap the number as well as size of warnings from e.g. (loop (warn ...)).
         (room (sb-thread:with-mutex ((guard-capture-lock capture))
                 (if (< (guard-capture-warning-count capture) 64)
                     (incf (guard-capture-warning-count capture))
                     (progn (setf (guard-capture-truncated capture) t) nil)))))
    (when room
      (let ((entry (json-object "severity" (typecase condition (sb-ext:compiler-note "note")
                                       (style-warning "style-warning") (t "warning"))
                                "message" (guard-condition-message condition))))
        (sb-thread:with-mutex ((guard-capture-lock capture))
          (push entry (guard-capture-warnings capture)))))
    ;; A compiler operation needs SBCL's own handlers to finish bookkeeping for
    ;; COMPILE-FILE's WARNING-P and FAILURE-P. Only eval opts into muffling.
    (when *guard-muffle-warnings*
      (let ((restart (find-restart 'muffle-warning condition)))
        (when restart (invoke-restart restart))))))

(defun guard-remaining (deadline)
  (/ (- deadline (get-internal-real-time)) internal-time-units-per-second))

(defun call-before-guard-deadline (thunk capture deadline default-code)
  "One dynamic boundary in the thread actually running THUNK. Return (values primary error)."
  (let* ((*guard-capture* capture) (*guard-partial-result* nil) (*guard-reader-stream* nil)
         (*guard-reader-source* nil) (*guard-muffle-warnings* nil)
         (*standard-output* (guard-capture-stdout capture)) (*error-output* (guard-capture-stderr capture))
         (*trace-output* *error-output*) (*standard-input* (make-string-input-stream ""))
         (*query-io* (make-two-way-stream *standard-input* *error-output*))
         (*debug-io* *query-io*) (*terminal-io* *query-io*) (*package* *package*)
         (*print-circle* t) (*print-readably* nil) (*print-pretty* nil)
         (*print-length* 100) (*print-level* 12))
    (block guarded
      (labels ((expired (&optional condition)
                 (declare (ignore condition))
                 (return-from guarded (values *guard-partial-result* (guard-timeout-error))))
               (fail (condition &optional hook)
                 (declare (ignore hook))
                 (when (typep condition 'sb-ext:timeout) (expired))
                 (return-from guarded
                   (values (or (and (typep condition 'agentlisp-protocol-error)
                                    (protocol-error-result condition)) *guard-partial-result*)
                           (guard-error condition default-code)))))
        (let ((*debugger-hook* #'fail) (sb-ext:*invoke-debugger-hook* #'fail))
          ;; Outer handler remains active inside a warning/serious-condition handler,
          ;; so a hanging implementation of PRINT-OBJECT cannot defeat the deadline.
          (handler-bind ((sb-ext:timeout #'expired))
            (let ((seconds (guard-remaining deadline)))
              (unless (plusp seconds) (expired))
              (sb-ext:with-timeout seconds
                (handler-bind (((or warning sb-ext:compiler-note) #'guard-note-warning)
                               (serious-condition
                                 (lambda (c)
                                   ;; SBCL re-signals these as notifications *before* it
                                   ;; sets failure-p. If unhandled, the hook still catches ERROR.
                                   (unless (typep c '(or sb-c:compiler-error sb-c:fatal-compiler-error))
                                     (fail c)))))
                  (let ((result (funcall thunk)))
                    (unless (plusp (guard-remaining deadline)) (expired))
                    (values result nil)))))))))))

;;;; Execution: lock acquisition, enqueue, main-thread work and caller wait all
;;;; spend the same monotonic time budget. No hooks are installed image-wide.

(defun call-guarded-operation (thunk capture deadline serialize-mutex)
  (flet ((run ()
           (unless (plusp (guard-remaining deadline)) (error 'sb-ext:timeout))
           (let ((result (funcall thunk)))
             (unless (hash-table-p result) (rpc-fail "INTERNAL_ERROR" "Operation did not return an object"))
             result)))
    (call-before-guard-deadline
     (lambda ()
       (if serialize-mutex
           (or (sb-thread:with-mutex (serialize-mutex :timeout (max 0 (guard-remaining deadline))) (run))
               (error 'sb-ext:timeout))
           (run)))
     capture deadline "EVAL_ERROR")))

(defun dispatch-guarded-operation (dispatch work capture deadline)
  (let ((lock (sb-thread:make-mutex :name "agentlisp dispatch"))
        (ready (sb-thread:make-semaphore :name "agentlisp dispatch completion"))
        (state :queued) result failure)
    (flet ((wrapper ()
             ;; Invoking the closure twice, or draining yesterday's queue, is a no-op.
             (let ((fn (sb-thread:with-mutex (lock)
                         (when (and (eq state :queued) (plusp (guard-remaining deadline)))
                           (setf state :running) (shiftf work nil)))))
               (when fn
                 (multiple-value-bind (r e) (funcall fn)
                   (sb-thread:with-mutex (lock)
                     (when (eq state :running)
                       (setf result r failure e state :done)
                       (sb-thread:signal-semaphore ready))))))
             (values)))
      (unwind-protect
           (multiple-value-bind (ignored dispatch-error)
               (call-before-guard-deadline (lambda () (funcall dispatch #'wrapper))
                                           capture deadline "DISPATCH_ERROR")
             (declare (ignore ignored))
             (cond (dispatch-error (values nil dispatch-error))
                   ((sb-thread:wait-on-semaphore ready :timeout (max 0 (guard-remaining deadline)))
                    (sb-thread:with-mutex (lock) (values result failure)))
                   (t (values nil (guard-timeout-error)))))
        ;; A frozen host may keep the wrapper indefinitely. Do not retain the
        ;; request's source, captures, or reply through that stale queue entry.
        (sb-thread:with-mutex (lock) (setf state :cancelled work nil result nil failure nil))))))

(defun merge-guard-stream (stream supplied)
  (multiple-value-bind (text clipped) (guard-stream-snapshot stream)
    (if (and (stringp supplied) (plusp (length supplied)))
        (multiple-value-bind (both more-clipped)
            (guard-render (lambda (s) (write-string supplied s) (write-string text s)) (guard-stream-limit stream))
          (values both (or clipped more-clipped)))
        (values text clipped))))

(defun finish-guard-result (result error capture)
  (let ((result (if (hash-table-p result) result (json-object))))
    (multiple-value-bind (out out-cut) (merge-guard-stream (guard-capture-stdout capture) (gethash "stdout" result))
      (multiple-value-bind (err err-cut) (merge-guard-stream (guard-capture-stderr capture) (gethash "stderr" result))
        (sb-thread:with-mutex ((guard-capture-lock capture))
          (let ((warnings (reverse (guard-capture-warnings capture)))
                (existing (gethash "warnings" result)))
            (when (or warnings error existing)
              (unless (and (vectorp existing) (not (stringp existing))) (setf existing #()))
              (setf (gethash "warnings" result) (if warnings (concatenate 'vector existing warnings) existing)))
            (setf (gethash "stdout" result) out (gethash "stderr" result) err
                  (gethash "truncated" result)
                  (json-bool (or out-cut err-cut (guard-capture-truncated capture)
                                 (member (gethash "truncated" result) '(:true t)))))))))
    (values result error)))

(defun run-with-guard (thunk &key (timeout-ms 10000) (max-output-bytes 262144) dispatch serialize-mutex)
  "Execute a result-object producer; return (values result-object error-object-or-nil)."
  (let* ((valid (and (integerp timeout-ms) (typep max-output-bytes '(integer 0 *))))
         (deadline (+ (get-internal-real-time)
                      (ceiling (* internal-time-units-per-second (if valid (min 600000 (max 10 timeout-ms)) 10)) 1000)))
         (capture (make-guard-capture (if valid (min +guard-output-ceiling+ max-output-bytes) 0))))
    (labels ((work () (call-guarded-operation thunk capture deadline serialize-mutex)))
      (multiple-value-bind (result error)
          (cond ((not valid) (values nil (json-object "code" "INVALID_PARAMS" "message"
                                                       "Expected integer timeout_ms and non-negative max_output_bytes")))
                (dispatch (dispatch-guarded-operation dispatch #'work capture deadline))
                (t (work)))
        (finish-guard-result result error capture)))))

(defun safe-eval-code (code &key (package "CL-USER") (timeout-ms 10000) (print-length 100) (print-level 12)
                              (max-output-bytes 262144) dispatch serialize-mutex)
  "Read ONE form in the current package and evaluate it before reading another."
  (run-with-guard
   (lambda ()
     (unless (and (stringp code) (stringp package) (typep print-length '(integer 0 *))
                  (typep print-level '(integer 0 *)))
       (rpc-fail "INVALID_PARAMS" "Expected code/package strings and non-negative print_length/print_level"))
     (let* ((*package* (or (find-package package) (find-package (string-upcase package))
                           (rpc-fail "UNKNOWN_PACKAGE" "Unknown package: ~A" package)))
            (*print-length* print-length) (*print-level* print-level) (*guard-muffle-warnings* t)
            (result (json-object "forms_evaluated" 0 "package" (package-name *package*)
                                 "values" (json-array) "warnings" (json-array)))
            (eof (gensym "EOF")) (last-values nil))
       (setf *guard-partial-result* result)
       (with-input-from-string (input code)
         (loop for form = (let ((*guard-reader-stream* input) (*guard-reader-source* code)) (read input nil eof))
               until (eq form eof)
               do (setf last-values (multiple-value-list (eval form)))
                  (incf (gethash "forms_evaluated" result))
                  (setf (gethash "package" result) (package-name *package*))))
       (let ((*print-length* print-length) (*print-level* print-level))
         (setf (gethash "values" result) (format-guard-values last-values)))
       result))
   :timeout-ms timeout-ms :max-output-bytes max-output-bytes :dispatch dispatch :serialize-mutex serialize-mutex))
