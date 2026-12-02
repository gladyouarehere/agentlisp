(in-package #:agentlisp-test)

(defun eval-local-fixture (n) (values (+ n 2) :second))

(defun eval-success (code &rest options)
  (multiple-value-bind (result error) (apply #'al::safe-eval-code code options)
    (when error (error "Unexpected ~A: ~A" (gethash "code" error) (gethash "message" error)))
    result))

(defun eval-error-code (code expected &rest options)
  (multiple-value-bind (result error) (apply #'al::safe-eval-code code options)
    (assert-true (hash-table-p error))
    (assert-equal expected (gethash "code" error))
    (values result error)))

(defun eval-printed-values (result) (coerce (gethash "values" result) 'list))

(deftest eval-reads-and-evaluates-sequentially
  (let* ((outer *package*)
         (r (eval-success "(in-package :agentlisp-test) (eval-local-fixture 40)")))
    (assert-equal "AGENTLISP-TEST" (gethash "package" r))
    (assert-equal 2 (gethash "forms_evaluated" r))
    (assert-equal '("42" ":SECOND") (eval-printed-values r))
    (assert-equal :false (gethash "truncated" r))
    (assert-true (eq outer *package*))
    (assert-equal (package-name (find-package :cl-user)) (gethash "package" (eval-success "nil")))
    (assert-equal '("42" ":SECOND") (eval-printed-values (eval-success "(eval-local-fixture 40)"
                                                                      :package "agentlisp-test")))))

(deftest eval-empty-forms-and-parameters
  (dolist (code '("" "  " "; just a comment" "#| block comment |#"))
    (let ((r (eval-success code)))
      (assert-equal 0 (gethash "forms_evaluated" r))
      (assert-equal nil (eval-printed-values r))))
  (assert-equal '("NIL") (eval-printed-values (eval-success "nil")))
  (assert-equal nil (eval-printed-values (eval-success "(values)")))
  (eval-error-code "t" "UNKNOWN_PACKAGE" :package "NO-SUCH-PKG-XYZ")
  (eval-error-code "t" "INVALID_PARAMS" :print-length -1)
  (eval-error-code nil "INVALID_PARAMS")
  ;; Even a malformed application-raised protocol condition is still a reply,
  ;; not an exception escaping into the host thread.
  (eval-error-code "(error 'al:agentlisp-protocol-error :result :oops)" "EVAL_ERROR"))

(deftest eval-reader-errors-are-local-to-the-reader
  (multiple-value-bind (r e) (eval-error-code (format nil "(princ :one)~%(+ 1 2") "READ_ERROR")
    (assert-equal "ONE" (gethash "stdout" r))
    (assert-equal 1 (gethash "forms_evaluated" r))
    (assert-equal 2 (gethash "line" (gethash "details" e)))
    (assert-true (plusp (gethash "position" (gethash "details" e)))))
  (eval-error-code "no-such-pkg-xyz:thing" "READ_ERROR")
  (eval-error-code "(read-from-string \"\")" "EVAL_ERROR"))

(deftest eval-debugger-hooks-do-not-escape
  (let* ((host-hook (lambda (&rest ignored) (declare (ignore ignored)) (error "Reached host debugger")))
         (*debugger-hook* host-hook) (sb-ext:*invoke-debugger-hook* host-hook))
    (dolist (code '("(/ 1 0)" "(error \"boom\")" "(break \"stop\")" "(cerror \"go\" \"continuable\")"))
      (multiple-value-bind (r e) (eval-error-code code "EVAL_ERROR")
        (declare (ignore r))
        (assert-true (plusp (length (gethash "condition_type" e))))
        (assert-true (plusp (length (gethash "message" e))))
        (assert-true (<= 1 (length (gethash "backtrace" e)) 40))
        (assert-true (every #'stringp (gethash "backtrace" e)))
        (assert-true (every #'stringp (gethash "restarts" e)))))
    (assert-true (eq *debugger-hook* host-hook))
    (assert-true (eq sb-ext:*invoke-debugger-hook* host-hook))))

(deftest eval-captures-output-and-structured-warnings
  (let ((r (eval-error-code
            "(princ \"prefix\") (princ \"error\" *error-output*) (princ \"+trace\" *trace-output*)
             (warn \"sample\") (warn 'style-warning) (signal 'sb-ext:compiler-note) (error \"done\")" "EVAL_ERROR")))
    (assert-equal "prefix" (gethash "stdout" r))
    (assert-equal "error+trace" (gethash "stderr" r))
    (assert-equal '("warning" "style-warning" "note")
                  (map 'list (lambda (item) (gethash "severity" item)) (gethash "warnings" r)))
    (assert-equal "sample" (gethash "message" (aref (gethash "warnings" r) 0)))))

(deftest eval-utf8-prefix-massive-output-and-circular-values
  (let ((r (eval-success "(dotimes (i 100000) (write-string \"0123456789\"))" :max-output-bytes 13)))
    (assert-equal "0123456789012" (gethash "stdout" r))
    (assert-equal :true (gethash "truncated" r)))
  (let ((r (eval-success "(princ \"🚀éa\") (princ \"abc🚀z\" *trace-output*) (values \"🚀éa\" 123456789)"
                         :max-output-bytes 5)))
    (assert-equal "🚀" (gethash "stdout" r))
    (assert-equal "abc" (gethash "stderr" r))
    (assert-equal '("\"🚀" "12345") (eval-printed-values r))
    (assert-equal :true (gethash "truncated" r)))
  (let ((r (eval-success "(write-char #\\x) (values)" :max-output-bytes 1)))
    (assert-equal :false (gethash "truncated" r)))
  (let ((r (eval-success "(let ((x (list 1 2))) (setf (cdr (last x)) x) x)")))
    (assert-true (search "#1=" (first (eval-printed-values r))))
    (assert-true (search "#1#" (first (eval-printed-values r)))))
  (assert-equal '("(1 ...)" "(#)")
                (eval-printed-values (eval-success "(values '(1 2 3) '((1)))" :print-length 1 :print-level 1))))

(deftest eval-shares-formatting-and-preserves-protocol-result
  (multiple-value-bind (result error)
      (al::run-with-guard
       (lambda ()
         (let ((partial (al::json-object "diagnostic" "earlier" "stderr" "prev" "truncated" :true)))
           (princ "now" *error-output*)
           (setf (gethash "values" partial) (al::format-guard-values (list "🚀more")))
           (error 'al:agentlisp-protocol-error :code "COMPILE_ERROR" :message "compile failed" :result partial)))
       :max-output-bytes 6)
    (assert-equal "COMPILE_ERROR" (gethash "code" error))
    (assert-equal "compile failed" (gethash "message" error))
    (assert-equal "earlier" (gethash "diagnostic" result))
    (assert-equal "prevno" (gethash "stderr" result))
    (assert-equal '("\"🚀m") (eval-printed-values result))
    (assert-equal :true (gethash "truncated" result)))
  (multiple-value-bind (r e)
      (al::run-with-guard (lambda () (al::json-object "text" (al::guard-output-string
                                                             (lambda (s) (princ "ABCDE" s)) :limit 3))))
    (assert-equal nil e)
    (assert-equal "ABC" (gethash "text" r))
    (assert-equal :true (gethash "truncated" r))))

(defun expect-eval-timeout (fn)
  ;; Enough slack for oversubscribed CI, much shorter than sleepers under test.
  (let ((start (get-internal-real-time)))
    (multiple-value-bind (r e) (funcall fn)
      (assert-equal "TIMEOUT" (and e (gethash "code" e)))
      (assert-true (< (- (get-internal-real-time) start) internal-time-units-per-second))
      r)))

(define-condition eval-bad-printer (error) ()
  (:report (lambda (condition stream) (declare (ignore condition stream)) (break "bad reporter"))))
(define-condition eval-slow-printer (error) ()
  (:report (lambda (condition stream) (declare (ignore condition stream)) (sleep 10))))

(deftest eval-hard-deadline-and-recovery
  (dolist (code '("(princ :start) (loop)" "(princ :start) (sleep 30)"))
    (let ((r (expect-eval-timeout (lambda () (al::safe-eval-code code :timeout-ms 100)))))
      (assert-equal "START" (gethash "stdout" r))))
  (eval-error-code "(error 'agentlisp-test::eval-bad-printer)" "EVAL_ERROR")
  (expect-eval-timeout (lambda () (al::safe-eval-code "(error 'agentlisp-test::eval-slow-printer)" :timeout-ms 60)))
  (assert-equal '("42") (eval-printed-values (eval-success "(+ 21 21)"))))

(deftest eval-times-out-waiting-for-serialization
  (let* ((mutex (sb-thread:make-mutex)) (locked (sb-thread:make-semaphore))
         (release (sb-thread:make-semaphore))
         (holder (sb-thread:make-thread
                  (lambda () (sb-thread:with-mutex (mutex)
                               (sb-thread:signal-semaphore locked) (sb-thread:wait-on-semaphore release))))))
    (unwind-protect
         (progn (assert-true (sb-thread:wait-on-semaphore locked :timeout 1))
                (let ((r (expect-eval-timeout (lambda () (al::safe-eval-code "(princ :ran)"
                                                                            :serialize-mutex mutex :timeout-ms 60)))))
                  (assert-equal "" (gethash "stdout" r))))
      (sb-thread:signal-semaphore release) (sb-thread:join-thread holder :timeout 2))
    (assert-equal '("5") (eval-printed-values (eval-success "(+ 2 3)" :serialize-mutex mutex)))))

(defvar *eval-fixture-ui* nil)

(defun call-with-test-ui (test)
  ;; Tiny host GUI queue. No sleeps for readiness, no mutation of global bindings.
  (let ((mutex (sb-thread:make-mutex)) (ready (sb-thread:make-semaphore)) (queue nil) (quit (gensym)))
    (flet ((submit (fn)
             (sb-thread:with-mutex (mutex) (setf queue (nconc queue (list fn))))
             (sb-thread:signal-semaphore ready)))
      (let ((thread (sb-thread:make-thread
                     (lambda () (let ((*eval-fixture-ui* sb-thread:*current-thread*))
                                  (loop for fn = (progn (sb-thread:wait-on-semaphore ready)
                                                        (sb-thread:with-mutex (mutex) (pop queue)))
                                        until (eq fn quit) do (funcall fn))))
                     :name "agentlisp test UI")))
        (unwind-protect (funcall test #'submit)
          (submit quit) (sb-thread:join-thread thread :timeout 2))))))

(deftest eval-dispatches-to-the-ui-with-its-own-guard
  (call-with-test-ui
   (lambda (dispatch)
     (assert-equal '("T") (eval-printed-values
                          (eval-success "(eq sb-thread:*current-thread* agentlisp-test::*eval-fixture-ui*)"
                                        :dispatch dispatch)))
     (eval-error-code "(break \"UI break\")" "EVAL_ERROR" :dispatch dispatch)
     (let ((r (expect-eval-timeout
               (lambda () (al::safe-eval-code "(princ :start) (sleep 10)" :dispatch dispatch :timeout-ms 100)))))
       (assert-equal "START" (gethash "stdout" r)))
     (assert-equal '("10") (eval-printed-values (eval-success "10" :dispatch dispatch))))))

(deftest eval-uses-one-deadline-across-enqueue-and-execution
  (call-with-test-ui
   (lambda (submit)
     (let ((completed nil))
       ;; Both delays individually fit. Resetting the budget at enqueue or at
       ;; execution would let the caller or the GUI complete this stale action.
       (expect-eval-timeout
        (lambda () (al::run-with-guard (lambda () (sleep 0.18) (setf completed t) (al::json-object))
                     :timeout-ms 240 :dispatch (lambda (fn) (sleep 0.12) (funcall submit fn)))))
       (eval-success "42" :dispatch submit) ; new UI work, after the first callback unwound
       (assert-true (not completed))))))

(deftest eval-cancels-stale-ui-work-and-bounds-the-hook-itself
  (let ((saved nil) (ran 0))
    (expect-eval-timeout (lambda () (al::run-with-guard (lambda () (incf ran) (al::json-object))
                                      :timeout-ms 50 :dispatch (lambda (fn) (setf saved fn)))))
    (funcall saved)
    (assert-equal 0 ran)
    (expect-eval-timeout (lambda () (al::run-with-guard (lambda () (incf ran) (al::json-object))
                                      :timeout-ms 50 :dispatch (lambda (fn) (setf saved fn) (sleep 10)))))
    (funcall saved)
    (assert-equal 0 ran))
  (eval-error-code "42" "DISPATCH_ERROR" :dispatch (lambda (fn) (declare (ignore fn)) (break "host failed")))
  (let ((ran 0))
    (multiple-value-bind (r e) (al::run-with-guard (lambda () (al::json-object "n" (incf ran)))
                                :dispatch (lambda (fn) (funcall fn) (funcall fn)))
      (assert-equal nil e) (assert-equal 1 (gethash "n" r)) (assert-equal 1 ran))))
