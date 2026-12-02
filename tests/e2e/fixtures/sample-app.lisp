;;;; agentlisp end-to-end sample application.
(defpackage #:sample-app
  (:use #:common-lisp)
  (:export #:answer #:target #:caller #:*shared* #:bump #:register-actions #:self-test
           #:stage-one #:stage-two))

(in-package #:sample-app)

(defun answer () 42)

(defun target (x)
  "Returns X plus two."
  (+ x 2))

(defparameter *shared* 7)

(defun caller (x)
  "Calls TARGET and reads *SHARED*."
  (+ (target x) *shared*))

(defun bump () (incf *shared*))

(defun register-actions ()
  "Register the fixture's actions on the running agentlisp server."
  (agentlisp:register-action "greet" (lambda () "hi")
                             :description "Return a greeting string")
  (agentlisp:register-action "echo" (lambda (args) (* 2 (gethash "n" args)))
                             :description "Double the n argument"))

(defun self-test ()
  "Stable assertions for ASDF test-op; independent of ANSWER mutations."
  (and (= (target 2) 4) (numberp *shared*)))

(defmacro stage-two (x) `(+ ,x 2))
(defmacro stage-one (x) `(stage-two ,x))
