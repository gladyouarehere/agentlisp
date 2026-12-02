;;;; Mock GUI main-thread dispatch fixture.
;;;; Loaded by a plain SBCL image that already loaded the agentlisp system:
;;;; every dispatched thunk runs on the "mock-ui-thread" while ping/info/logs
;;;; keep answering off-thread. PAUSE-UI arms a deterministic gate on the NEXT
;;;; queued thunk so the test can expire the caller's deadline, test off-thread
;;;; RPCs, and then send "RESUME" on stdin to drain and skip the cancelled work.

(defpackage #:gui-fixture
  (:use #:common-lisp)
  (:export #:*stale-runs*))
(in-package #:gui-fixture)

(defparameter *stale-runs* 0)
(defparameter *pause-next* nil)
(defparameter *queue* '())
(defparameter *queue-lock* (sb-thread:make-mutex :name "mock ui queue"))
(defparameter *queue-cvar* (sb-thread:make-waitqueue :name "mock ui cvar"))
(defparameter *resume-sem* (sb-thread:make-semaphore :name "mock ui resume"))

(defun enqueue-on-ui-thread (thunk)
  (sb-thread:with-mutex (*queue-lock*)
    (setf *queue* (nconc *queue* (list thunk)))
    (sb-thread:condition-notify *queue-cvar*)))

(defun drain-one ()
  (multiple-value-bind (work pause-p)
      (sb-thread:with-mutex (*queue-lock*)
        (loop until *queue*
              do (sb-thread:condition-wait *queue-cvar* *queue-lock*))
        (let ((p *pause-next*))
          (setf *pause-next* nil)
          (values (pop *queue*) p)))
    (when pause-p
      (format t "~&UI-PAUSED~%")
      (finish-output t)
      (sb-thread:wait-on-semaphore *resume-sem*))
    (when work (ignore-errors (funcall work)))
    (when pause-p
      (format t "~&UI-DRAINED~%")
      (finish-output t))))

(defun ui-main () (loop (drain-one)))

(defun stdin-control ()
  (loop for line = (read-line *standard-input* nil nil)
        while line
        do (when (search "RESUME" line)
             (sb-thread:signal-semaphore *resume-sem*)))
  ;; Also unblock on EOF so cleanup never stalls.
  (sb-thread:signal-semaphore *resume-sem*))

(sb-thread:make-thread #'ui-main :name "mock-ui-thread")
(sb-thread:make-thread #'stdin-control :name "mock-ui-stdin")

(agentlisp:start
 :name "gui"
 :description "Mock GUI dispatch fixture"
 :socket-dir (or (sb-ext:posix-getenv "AGENTLISP_DIR")
                 (error "AGENTLISP_DIR must be set"))
 :dispatch #'enqueue-on-ui-thread)

(agentlisp:register-action
 "pause-ui" (lambda ()
              (sb-thread:with-mutex (*queue-lock*)
                (setf *pause-next* t)))
 :description "Pause the UI thread on the next dispatched thunk until RESUME on stdin")

(format t "~&GUI-READY~%")
(finish-output t)
(agentlisp:wait)
