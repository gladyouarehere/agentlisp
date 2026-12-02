(defpackage #:agentlisp-test
  (:use #:cl)
  (:export #:deftest #:assert-equal #:assert-true #:assert-signals #:run-all))
(in-package #:agentlisp-test)

(defvar *tests* '())

(defmacro deftest (name &body forms)
  `(progn (defun ,name () ,@forms) (pushnew ',name *tests*)))

(defmacro assert-true (form)
  `(unless ,form (error "Expected true: ~S" ',form)))

(defmacro assert-equal (expected actual &optional (test '#'equal))
  (let ((a (gensym)) (b (gensym)))
    `(let ((,a ,expected) (,b ,actual))
       (unless (funcall ,test ,a ,b)
         (error "~S: expected ~S, got ~S" ',actual ,a ,b)))))

(defmacro assert-signals (condition-type &body forms)
  `(unless (handler-case (progn ,@forms nil) (,condition-type () t))
     (error "Expected a ~S from ~S" ',condition-type ',forms)))

(deftest package-contract
  (assert-equal 1 al:*protocol-version*)
  (assert-true (eq (find-package :agentlisp) (find-package :al)))
  (assert-signals al:agentlisp-error (al::rpc-fail "INVALID_PARAMS" "bad input")))

(defun run-all (&key (exit t))
  "Run registered tests. ASDF passes :EXIT NIL to avoid exiting its host image."
  (let ((failures 0) (*print-circle* t) (*print-level* 8) (*print-length* 40))
    (dolist (test (reverse *tests*))
      (handler-case (progn (funcall test) (format t "ok     ~A~%" test))
        (serious-condition (c)
          (incf failures) (format *error-output* "FAIL   ~A: ~A~%" test c))))
    (format t "~&~D test~:P, ~D failure~:P.~%" (length *tests*) failures)
    (cond (exit (sb-ext:exit :code (if (zerop failures) 0 1)))
          ((plusp failures) (error "agentlisp: ~D test failure~:P" failures))
          (t t))))
