(in-package #:agentlisp-test)

(defun log-field (entries key)
  (map 'list (lambda (entry) (gethash key entry)) entries))

(deftest ring-cursors-and-clear
  (assert-equal "2024-02-29T23:59:07Z" (al::format-rfc3339-utc (encode-universal-time 7 59 23 29 2 2024 0)))
  (let ((r (al::make-log-ring-buffer :max-entries 3)))
    (multiple-value-bind (entries seq dropped) (al::ringbuf-query r)
      (assert-true (and (vectorp entries) (not (stringp entries)) (zerop (length entries))))
      (assert-equal '(0 0) (list seq dropped)))
    (loop for i from 1 to 5 do (assert-equal i (al::ringbuf-push r :warn "app" (format nil "line ~D" i))))
    (multiple-value-bind (entries seq dropped) (al::ringbuf-query r)
      (assert-equal '(5 2) (list seq dropped))
      (assert-equal '(3 4 5) (log-field entries "seq"))
      (assert-equal '("line 3" "line 4" "line 5") (log-field entries "message"))
      (let ((e (aref entries 0)))
        (assert-equal 5 (hash-table-count e))
        (assert-equal "warn" (gethash "level" e)) (assert-equal "app" (gethash "stream" e))
        (assert-equal 20 (length (gethash "ts" e)))
        (assert-equal #\Z (char (gethash "ts" e) 19))))
    (assert-equal '(4 5) (log-field (al::ringbuf-query r :tail 2) "seq"))
    (assert-equal '(5) (log-field (al::ringbuf-query r :since-seq 4) "seq"))
    (assert-equal 0 (length (al::ringbuf-query r :since-seq 999999)))
    (multiple-value-bind (entries seq dropped) (al::ringbuf-query r :tail 0)
      (assert-equal '(0 5 2) (list (length entries) seq dropped)))
    (al::ringbuf-clear r)
    (multiple-value-bind (entries seq dropped) (al::ringbuf-query r)
      (assert-equal '(0 5 2) (list (length entries) seq dropped)))
    (assert-equal 6 (al::ringbuf-push r :info :app "after clear"))
    (assert-equal '(6) (log-field (al::ringbuf-query r :since-seq 5) "seq"))))

(deftest ring-payload-bounds-and-ownership
  ;; Actual payload sizes are 6, 4, and 2 octets, not 2, 2, and 1 characters.
  (let ((r (al::make-log-ring-buffer :max-entries 10 :max-bytes 10)))
    (al::ringbuf-push r :info :app "🚀é") (al::ringbuf-push r :info :stdout "éé")
    (assert-equal '(1 2) (log-field (al::ringbuf-query r) "seq"))
    (al::ringbuf-push r :error :stderr "é")
    (multiple-value-bind (entries seq dropped) (al::ringbuf-query r)
      (assert-equal '(3 1) (list seq dropped))
      (assert-equal '(2 3) (log-field entries "seq")))
    (al::ringbuf-push r :info :app "🚀🚀🚀")
    (assert-equal '("é" "🚀🚀") (log-field (al::ringbuf-query r) "message")))
  (let ((r (al::make-log-ring-buffer)) (text (copy-seq "before")))
    (al::ringbuf-push r :debug :app text)
    (setf (char text 0) #\X)
    (let ((e (aref (al::ringbuf-query r) 0)))
      (assert-equal "before" (gethash "message" e))
      (setf (char (gethash "message" e) 0) #\x (gethash "seq" e) -1))
    (al::ringbuf-push r :debug :app (make-string 5000 :initial-element #\🚀))
    (let ((both (al::ringbuf-query r)))
      (assert-equal '(1 2) (log-field both "seq"))
      (assert-equal "before" (gethash "message" (aref both 0)))
      (assert-equal (make-string 2048 :initial-element #\🚀) (gethash "message" (aref both 1)))))
  (dolist (r (list (al::make-log-ring-buffer :max-entries 0) (al::make-log-ring-buffer :max-bytes 0)))
    (al::ringbuf-push r :info :app "ignored")
    (multiple-value-bind (entries seq dropped) (al::ringbuf-query r)
      (assert-equal '(0 1 1) (list (length entries) seq dropped)))))

(deftest ring-concurrent-writers
  ;; Each message has 9 UTF-8 bytes. The byte limit holds 173, even though
  ;; the slot count allows 350. All 1600 returned cursors must be unique.
  (let* ((r (al::make-log-ring-buffer :max-entries 350 :max-bytes (+ (* 9 173) 2)))
         (gate (sb-thread:make-semaphore :count 0))
         (seen (make-array 1601 :element-type 'bit :initial-element 0))
         (workers (loop for i below 8 collect
                    (let ((id i))
                      (sb-thread:make-thread
                       (lambda ()
                         (handler-case
                             (progn (sb-thread:wait-on-semaphore gate)
                                    (loop for j below 200 collect
                                      (al::ringbuf-push r :info :app (format nil "🚀~D/~3,'0D" id j))))
                           (error (e) e))) :name "agentlisp ring test writer")))))
    (unwind-protect
         (progn
           (sb-thread:signal-semaphore gate 8)
           (dolist (w workers)
             (let ((seqs (sb-thread:join-thread w :timeout 10 :default :timeout)))
               (when (typep seqs 'error) (error seqs))
               (assert-true (listp seqs)) (assert-equal 200 (length seqs))
               (assert-true (apply #'< seqs))
               (dolist (seq seqs) (assert-equal 0 (bit seen seq)) (setf (bit seen seq) 1))))
           (assert-equal 1600 (count 1 seen))
           (multiple-value-bind (entries seq dropped) (al::ringbuf-query r :tail 5000)
             (assert-equal '(1600 1427) (list seq dropped))
             (assert-equal (loop for n from 1428 to 1600 collect n) (log-field entries "seq"))
             (assert-equal (* 9 173)
                           (loop for message in (log-field entries "message")
                                 sum (length (sb-ext:string-to-octets message :external-format :utf-8)))))
           (assert-equal '(1597 1598 1599 1600) (log-field (al::ringbuf-query r :since-seq 1596) "seq")))
      (dolist (w workers) (when (sb-thread:thread-alive-p w) (sb-thread:terminate-thread w))))))

(deftest tee-lines-flush-and-forward
  (let* ((r (al::make-log-ring-buffer)) (out (make-string-output-stream))
         (tee (make-instance 'al::agentlisp-tee-stream :target out :label "stdout" :ringbuf r)))
    (write-char #\X tee) (write-string "a🚀z" tee :start 1 :end 2)
    (assert-equal (sb-kernel:charpos out) (sb-gray:stream-line-column tee))
    (assert-equal "X🚀" (get-output-stream-string out)) ; forwarded *before* any capture flush
    (assert-equal 0 (length (al::ringbuf-query r)))
    (force-output tee)
    (terpri tee) (terpri tee) ; first terminates already-flushed text; second is a blank line
    (write-line "abc" tee) (write-sequence "xyz" tee) (finish-output tee) (finish-output tee)
    (let ((entries (al::ringbuf-query r)))
      (assert-equal '("X🚀" "" "abc" "xyz") (log-field entries "message"))
      (assert-equal '("info" "info" "info" "info") (log-field entries "level")))
    (assert-equal (format nil "~%~%abc~%xyz") (get-output-stream-string out))))

(deftest tee-long-unicode-lines
  (let* ((r (al::make-log-ring-buffer)) (out (make-string-output-stream))
         (tee (make-instance 'al::agentlisp-tee-stream :target out :label "stderr" :ringbuf r))
         (rockets (make-string 3072 :initial-element #\🚀))
         (ascii (make-string 4095 :initial-element #\a)))
    (write-line rockets tee) ; ends exactly at a chunk boundary: no extra empty entry
    (write-string ascii tee) (write-char #\🚀 tee) (finish-output tee)
    (let* ((entries (al::ringbuf-query r)) (messages (log-field entries "message")))
      (assert-equal '(1024 1024 1024 4095 1) (mapcar #'length messages))
      (assert-equal (concatenate 'string rockets ascii "🚀") (apply #'concatenate 'string messages))
      (assert-true (every (lambda (s) (equal s "stderr")) (log-field entries "stream")))
      (assert-true (every (lambda (s) (equal s "error")) (log-field entries "level"))))
    (assert-equal (format nil "~A~%~A🚀" rockets ascii) (get-output-stream-string out))))

(deftest tee-process-global-install-and-cross-thread-restore
  (let* ((original-out (sb-ext:symbol-global-value '*standard-output*))
         (original-err (sb-ext:symbol-global-value '*error-output*))
         (out (make-string-output-stream)) (err (make-string-output-stream))
         (local-out (make-string-output-stream)) (local-err (make-string-output-stream))
         (r (al::make-log-ring-buffer)))
    (unwind-protect
         (progn
           (setf (sb-ext:symbol-global-value '*standard-output*) out
                 (sb-ext:symbol-global-value '*error-output*) err)
           (let ((*standard-output* local-out) (*error-output* local-err))
             (al::install-output-capture r)
             (let ((tee (sb-ext:symbol-global-value '*standard-output*)))
               (assert-true (typep tee 'al::agentlisp-tee-stream))
               (al::install-output-capture r) ; idempotent, not nested
               (assert-true (eq tee (sb-ext:symbol-global-value '*standard-output*)))
               (assert-signals al:agentlisp-error (al::install-output-capture (al::make-log-ring-buffer)))
               (write-string "private out" *standard-output*) (write-string "private err" *error-output*)
               (let* ((worker
                        (sb-thread:make-thread
                         (lambda ()
                           (handler-case
                               (progn
                                 (write-line "from worker" *standard-output*)
                                 (write-string "partial stderr" *error-output*)
                                 (let ((*standard-output* local-err) (*error-output* local-out))
                                   (al::uninstall-output-capture)
                                   (and (eq *standard-output* local-err) (eq *error-output* local-out))))
                             (error (e) e))) :name "agentlisp capture test uninstaller"))
                      (result (sb-thread:join-thread worker :timeout 5 :default :timeout)))
                 (when (typep result 'error) (error result))
                 (assert-equal t result))
               (assert-true (eq (sb-ext:symbol-global-value '*standard-output*) out))
               (assert-true (eq (sb-ext:symbol-global-value '*error-output*) err))
               (assert-true (eq *standard-output* local-out)) (assert-true (eq *error-output* local-err))
               (assert-true (not (al::uninstall-output-capture)))
               (write-string "after stop" tee) (finish-output tee))) ; stale handle only forwards
           (assert-equal "private out" (get-output-stream-string local-out))
           (assert-equal "private err" (get-output-stream-string local-err))
           (assert-equal (format nil "from worker~%after stop") (get-output-stream-string out))
           (assert-equal "partial stderr" (get-output-stream-string err))
           (let ((entries (al::ringbuf-query r)))
             (assert-equal '("from worker" "partial stderr") (log-field entries "message"))
             (assert-equal '("stdout" "stderr") (log-field entries "stream"))))
      (unwind-protect (al::uninstall-output-capture)
        (setf (sb-ext:symbol-global-value '*standard-output*) original-out
              (sb-ext:symbol-global-value '*error-output*) original-err)))))
