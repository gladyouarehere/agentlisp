(in-package #:agentlisp)

(defun format-rfc3339-utc (&optional (time (get-universal-time)))
  (multiple-value-bind (sec min hour day month year) (decode-universal-time time 0)
    (format nil "~4,'0D-~2,'0D-~2,'0DT~2,'0D:~2,'0D:~2,'0DZ" year month day hour min sec)))

(defconstant +log-entry-max-bytes+ 8192)
(defconstant +tee-chunk-bytes+ 4096)

(defstruct (%log-entry (:constructor %log-entry (seq ts level stream message bytes)))
  seq ts level stream message bytes)

(defstruct (log-ring-buffer (:constructor %make-log-ring-buffer (slots max-bytes)))
  (lock (sb-thread:make-mutex :name "agentlisp log ring") :read-only t)
  (slots #() :type simple-vector :read-only t)
  (max-bytes 0 :read-only t)
  (head 0) (count 0) (bytes 0) (latest-seq 0) (dropped 0))

(defun make-log-ring-buffer (&key (max-entries 1000) (max-bytes 262144))
  "Bound retained UTF-8 message payload by MAX-BYTES and metadata by MAX-ENTRIES."
  (check-type max-entries (integer 0 *))
  (check-type max-bytes (integer 0 *))
  (%make-log-ring-buffer (make-array max-entries :initial-element nil) max-bytes))

(defun %bounded-log-message (text limit)
  ;; Do not allocate an octet vector proportional to a possibly enormous input.
  ;; Own the resulting string: a caller (including our tee) may reuse TEXT.
  (let ((end 0) (bytes 0) (repair nil))
    (loop for c across text for width = (%utf8-width c)
          while (<= (+ bytes width) limit) do
            (incf end) (incf bytes width)
            (when (%json-surrogate-p (char-code c)) (setf repair t)))
    (let ((message (subseq text 0 end)))
      (when repair
        (nsubstitute-if (code-char #xfffd) (lambda (c) (%json-surrogate-p (char-code c))) message))
      (values message bytes))))

(defun %evict-log-entry (buf)
  ;; Caller owns the mutex and COUNT is positive.
  (let* ((slots (log-ring-buffer-slots buf)) (i (log-ring-buffer-head buf)))
    (decf (log-ring-buffer-bytes buf) (%log-entry-bytes (aref slots i)))
    (setf (aref slots i) nil (log-ring-buffer-head buf) (mod (1+ i) (length slots)))
    (decf (log-ring-buffer-count buf))
    (incf (log-ring-buffer-dropped buf))))

(defun ringbuf-push (buf level stream message)
  "Append a bounded copy of MESSAGE and return its sequence, even if capacity is zero."
  (check-type message string)
  (let ((level (or (find level '("debug" "info" "warn" "error") :test #'string-equal)
                   (error 'agentlisp-error :message "Invalid log level")))
        (stream (or (find stream '("app" "stdout" "stderr") :test #'string-equal)
                    (error 'agentlisp-error :message "Invalid log stream")))
        (limit (log-ring-buffer-max-bytes buf))
        (slots (log-ring-buffer-slots buf)))
    (multiple-value-bind (text bytes) (%bounded-log-message message (min limit +log-entry-max-bytes+))
      (let ((timestamp (format-rfc3339-utc)))
        (sb-thread:with-mutex ((log-ring-buffer-lock buf))
          ;; LOG-MESSAGE can run inside an interruptible/timed host callback.
          ;; Never expose half an eviction or a cursor with no matching slot.
          (sb-sys:without-interrupts
            (let ((seq (incf (log-ring-buffer-latest-seq buf))))
              (cond ((or (zerop limit) (zerop (length slots))) (incf (log-ring-buffer-dropped buf)))
                    (t
                     (loop while (or (= (log-ring-buffer-count buf) (length slots))
                                     (> (+ bytes (log-ring-buffer-bytes buf)) limit))
                           do (%evict-log-entry buf))
                     (let ((i (mod (+ (log-ring-buffer-head buf) (log-ring-buffer-count buf))
                                   (length slots))))
                       (setf (aref slots i) (%log-entry seq timestamp level stream text bytes)))
                     (incf (log-ring-buffer-count buf))
                     (incf (log-ring-buffer-bytes buf) bytes)))
              seq)))))))

(defun %log-entry-json (entry)
  ;; Don't let mutation of a query result alter the retained entry or wire labels.
  (json-object "seq" (%log-entry-seq entry) "ts" (copy-seq (%log-entry-ts entry))
               "level" (copy-seq (%log-entry-level entry)) "stream" (copy-seq (%log-entry-stream entry))
               "message" (copy-seq (%log-entry-message entry))))

(defun ringbuf-query (buf &key (tail 100) (since-seq 0))
  "Return the newest TAIL eligible entries in ascending sequence order, plus
LATEST-SEQ and cumulative capacity evictions, all from one snapshot."
  (check-type tail (integer 0 *))
  (check-type since-seq (integer 0 *))
  (multiple-value-bind (snapshot latest dropped)
      (sb-thread:with-mutex ((log-ring-buffer-lock buf))
        (let* ((latest (log-ring-buffer-latest-seq buf)) (count (log-ring-buffer-count buf))
               ;; Retained entries always form a contiguous suffix ending at LATEST.
               (n (max 0 (min tail count (- latest since-seq))))
               (start (+ (log-ring-buffer-head buf) (- count n)))
               (slots (log-ring-buffer-slots buf)) (result (make-array n)))
          (dotimes (i n) (setf (aref result i) (aref slots (mod (+ start i) (length slots)))))
          (values result latest (log-ring-buffer-dropped buf))))
    ;; Slots are replaced, not mutated. Build wire objects outside the mutex.
    (values (map 'simple-vector #'%log-entry-json snapshot) latest dropped)))

(defun ringbuf-clear (buf)
  "Forget the payloads, not the sequence cursor or cumulative capacity evictions."
  (sb-thread:with-mutex ((log-ring-buffer-lock buf))
    (sb-sys:without-interrupts
      (fill (log-ring-buffer-slots buf) nil)
      (setf (log-ring-buffer-head buf) 0 (log-ring-buffer-count buf) 0 (log-ring-buffer-bytes buf) 0))
    t))

;;; Serialize forwarding and line assembly with the same per-stream mutex. The
;;; target is never replaced with a sink, nor flushed on each write. Only the
;;; capture side is chunked; the target receives exactly the caller's characters.
(defclass agentlisp-tee-stream (sb-gray:fundamental-character-output-stream)
  ((target :initarg :target :reader %tee-target)
   (ring :initarg :ringbuf :accessor %tee-ring)
   (label :initarg :label :initarg :stream-label :reader %tee-label)
   (lock :initform (sb-thread:make-mutex :name "agentlisp output tee") :reader %tee-lock)
   (pending :initform (make-array 128 :element-type 'character :adjustable t :fill-pointer 0)
            :reader %tee-pending)
   (bytes :initform 0 :accessor %tee-bytes)
   ;; Did this logical line already emit a chunk? Avoid a spurious empty entry
   ;; when a newline immediately follows an explicit flush or a full chunk.
   (continued :initform nil :accessor %tee-continued)))

(defun %tee-flush (tee &optional include-empty)
  ;; Caller owns the tee mutex. RINGBUF-PUSH copies PENDING before its reuse.
  (let ((text (%tee-pending tee)) (ring (%tee-ring tee)))
    (when (and ring (or include-empty (plusp (length text))))
      (ringbuf-push ring (if (string= (%tee-label tee) "stderr") "error" "info") (%tee-label tee) text)
      (setf (fill-pointer text) 0 (%tee-bytes tee) 0 (%tee-continued tee) t))))

(defun %tee-record-char (tee char)
  (cond ((char= char #\Newline)
         (%tee-flush tee (not (%tee-continued tee)))
         (setf (%tee-continued tee) nil))
        (t
         (let ((width (%utf8-width char)))
           (when (> (+ (%tee-bytes tee) width) +tee-chunk-bytes+) (%tee-flush tee))
           (vector-push-extend char (%tee-pending tee))
           (incf (%tee-bytes tee) width)
           (when (= (%tee-bytes tee) +tee-chunk-bytes+) (%tee-flush tee))))))

(defmethod sb-gray:stream-write-char ((tee agentlisp-tee-stream) char)
  (sb-thread:with-mutex ((%tee-lock tee))
    (write-char char (%tee-target tee))
    (when (%tee-ring tee) (%tee-record-char tee char)))
  char)

(defmethod sb-gray:stream-write-string ((tee agentlisp-tee-stream) string &optional (start 0) end)
  (sb-thread:with-mutex ((%tee-lock tee))
    (write-string string (%tee-target tee) :start start :end end)
    (when (%tee-ring tee)
      (loop for i from start below (or end (length string)) do (%tee-record-char tee (char string i)))))
  string)

(defmethod sb-gray:stream-terpri ((tee agentlisp-tee-stream))
  (sb-gray:stream-write-char tee #\Newline)
  nil)

(defmethod sb-gray:stream-finish-output ((tee agentlisp-tee-stream))
  (sb-thread:with-mutex ((%tee-lock tee)) (%tee-flush tee) (finish-output (%tee-target tee))))

(defmethod sb-gray:stream-force-output ((tee agentlisp-tee-stream))
  (sb-thread:with-mutex ((%tee-lock tee)) (%tee-flush tee) (force-output (%tee-target tee))))

(defmethod sb-gray:stream-line-column ((tee agentlisp-tee-stream))
  ;; Unlike calling the Gray generic directly, CHARPOS handles native streams too.
  (sb-thread:with-mutex ((%tee-lock tee)) (sb-kernel:charpos (%tee-target tee))))

(defvar *output-capture-lock* (sb-thread:make-mutex :name "agentlisp output installation"))
(defvar *installed-output-capture* nil) ; (stdout-tee stderr-tee), or NIL

(defun install-output-capture (ringbuf)
  "Tee the process-global outputs, leaving every thread's dynamic bindings alone."
  (check-type ringbuf log-ring-buffer)
  (sb-thread:with-mutex (*output-capture-lock*)
    (when *installed-output-capture*
      (if (eq ringbuf (%tee-ring (first *installed-output-capture*)))
          (return-from install-output-capture t)
          (error 'agentlisp-error :message "Output capture already installed")))
    (flet ((tee (symbol label)
             (make-instance 'agentlisp-tee-stream :target (sb-ext:symbol-global-value symbol)
                            :ringbuf ringbuf :label label)))
      (let* ((out (tee '*standard-output* "stdout")) (err (tee '*error-output* "stderr"))
             (capture (list out err)))
        (sb-sys:without-interrupts
          (setf (sb-ext:symbol-global-value '*standard-output*) out
                (sb-ext:symbol-global-value '*error-output*) err
                *installed-output-capture* capture))
        t))))

(defun %detach-tee (tee)
  (sb-thread:with-mutex ((%tee-lock tee))
    (unwind-protect (%tee-flush tee) (setf (%tee-ring tee) nil))))

(defun uninstall-output-capture ()
  "Restore the original globals from any thread, and flush trailing log text.
Do not overwrite a stream independently replaced by the host after installation."
  (let ((capture
          (sb-thread:with-mutex (*output-capture-lock*)
            (when *installed-output-capture*
              (destructuring-bind (out err) *installed-output-capture*
                (sb-sys:without-interrupts
                  (when (eq (sb-ext:symbol-global-value '*standard-output*) out)
                    (setf (sb-ext:symbol-global-value '*standard-output*) (%tee-target out)))
                  (when (eq (sb-ext:symbol-global-value '*error-output*) err)
                    (setf (sb-ext:symbol-global-value '*error-output*) (%tee-target err)))
                  (shiftf *installed-output-capture* nil)))))))
    ;; Globals are restored before waiting for a writer. Even a cached handle
    ;; to an old tee will just forward once detached; it won't retain the ring.
    (when capture
      (unwind-protect (%detach-tee (first capture)) (%detach-tee (second capture)))
      t)))
