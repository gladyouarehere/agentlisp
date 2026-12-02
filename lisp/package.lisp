(defpackage #:agentlisp
  (:use #:cl)
  (:nicknames #:al)
  (:export #:start #:stop #:running-p #:wait #:current-info #:update-meta
           #:register-action #:unregister-action #:log-message #:clear-logs
           #:agentlisp-error #:agentlisp-json-error #:agentlisp-protocol-error
           #:*protocol-version*))

(in-package #:agentlisp)

(defparameter *protocol-version* 1)

(define-condition agentlisp-error (error)
  ((message :initarg :message :reader agentlisp-error-message
            :initform "agentlisp error"))
  (:report (lambda (c stream) (write-string (agentlisp-error-message c) stream))))

(define-condition agentlisp-json-error (agentlisp-error) ())

(define-condition agentlisp-protocol-error (agentlisp-error)
  ((code :initarg :code :reader protocol-error-code)
   (result :initarg :result :initform nil :reader protocol-error-result)))

(defun rpc-fail (code format-control &rest args)
  "Signal a wire-level failure within a guarded request."
  (error 'agentlisp-protocol-error :code code :message (apply #'format nil format-control args)))
