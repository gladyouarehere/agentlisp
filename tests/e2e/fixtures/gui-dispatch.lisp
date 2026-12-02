;;;; Mock GUI main-thread dispatch fixture.
;;;; Loaded by a plain SBCL image that already loaded the agentlisp system:
;;;; every dispatched thunk runs on the "mock-ui-thread" while ping/info/logs
;;;; keep answering off-thread. PAUSE-UI delays the NEXT queued thunk so a
;;;; caller deadline can expire first and cancel it as stale work.

(defpackage #:gui-fixture
  (:use #:common-lisp)
  (:export #:*stale-runs*))
(in-package #:gui-fixture)

(defparameter *stale-runs* 0)
(defparameter *pause-seconds* 0)
(defparameter *queue* '())
(defparameter *queue-lock* (sb-thread:make-mutex :name "mock ui queue"))
(defparameter *queue-cvar* (sb-thread:make-waitqueue :name "mock ui cvar"))

(defun enqueue-on-ui-thread (thunk)
  (sb-thread:with-mutex (*queue-lock*)
    (push thunk *queue*)
    (sb-thread:condition-notify *queue-cvar*)))

(defun drain-one ()
  (let ((work (sb-thread:with-mutex (*queue-lock*)
                (loop until *queue*
                      do (sb-thread:condition-wait *queue-cvar* *queue-lock*))
                (pop *queue*))))
    (when (plusp *pause-seconds*)
      (let ((pause *pause-seconds*))
        (setf *pause-seconds* 0)
        (sleep pause)))
    (when work (ignore-errors (funcall work)))))

(defun ui-main () (loop (drain-one)))

(sb-thread:make-thread #'ui-main :name "mock-ui-thread")

(agentlisp:start
 :name "gui"
 :description "Mock GUI dispatch fixture"
 :socket-dir (or (sb-ext:posix-getenv "AGENTLISP_DIR")
                 (error "AGENTLISP_DIR must be set"))
 :dispatch #'enqueue-on-ui-thread)

(agentlisp:register-action
 "pause-ui" (lambda () (setf *pause-seconds* 4))
 :description "Delay the next dispatched thunk by four seconds")

(format t "~&GUI-READY~%")
(finish-output t)
(agentlisp:wait)
