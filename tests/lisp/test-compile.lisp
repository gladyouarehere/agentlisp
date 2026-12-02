(in-package #:agentlisp-test)

;;; Keep the user project, compiler work directory and test package distinct;
;;; check for FASLs in the project AND leftover files/directories in the latter.
(defun call-with-compiler-fixture (function)
  (let* ((name (sb-posix:mkdtemp "/tmp/al-compiler-test-XXXXXX"))
         (root (sb-ext:parse-native-namestring name nil #P"/" :as-directory t))
         (src (merge-pathnames "src/" root)) (tmp (merge-pathnames "tmp/" root))
         (pkg (make-package (file-namestring name) :use '("COMMON-LISP"))))
    (unwind-protect
         (progn
           (ensure-directories-exist src) (ensure-directories-exist tmp)
           ;; ASDF:TEST-SYSTEM itself establishes a session in this thread.
           ;; The fixture is a separate application: its own load/test/force
           ;; operations must not inherit the runner's forcing decisions.
           (let ((uiop:*temporary-directory* tmp) (asdf/session:*asdf-session* nil))
             (funcall function src pkg))
           (assert-true (null (directory (merge-pathnames "*.fasl" src))))
           (assert-true (null (uiop:directory-files tmp)))
           (assert-true (null (uiop:subdirectories tmp))))
      (delete-package pkg)
      (uiop:delete-directory-tree root :validate (lambda (path) (equal (truename path) root))))))

(defun fixture-source (file package &rest lines)
  (with-open-file (s file :direction :output :if-exists :supersede :if-does-not-exist :create
                          :external-format :utf-8)
    (format s "(in-package ~S)~%" (package-name package))
    (dolist (line lines) (write-line line s)))
  (sb-ext:native-namestring file))

(defun checked-op (thunk &key error-code (timeout-ms 5000) (cap 262144))
  (multiple-value-bind (r e) (al::run-with-guard thunk :timeout-ms timeout-ms :max-output-bytes cap)
    (unless (equal error-code (when e (gethash "code" e)))
      (error "Expected ~S, got ~A with result ~A" error-code (al::json-encode (or e :null)) (al::json-encode r)))
    (assert-true (hash-table-p r))
    ;; Especially catch missing :NULL, booleans or arrays on error paths.
    (assert-true (hash-table-p (al::json-decode (al::json-encode r))))
    r))

(defun has-diagnostic (result severity &optional file)
  (find-if (lambda (d) (and (equal severity (gethash "severity" d))
                             (plusp (length (gethash "message" d)))
                             (or (not file) (equal file (gethash "file" d)))))
           (gethash "diagnostics" result)))

(deftest compile-check-load-and-warnings
  (call-with-compiler-fixture
   (lambda (src pkg)
     ;; Literal native file names must not be reinterpreted as Lisp wildcards.
     (let* ((file (make-pathname :name "example[1]" :type "lisp" :defaults src))
            (path (fixture-source file pkg "(defun answer () 41)" "(write-line \"actually loaded\")"))
            (r (checked-op (lambda () (al::compile-file-op path)))))
       (assert-equal (list path :true :false :false :false)
                     (loop for k in '("path" "compiled" "loaded" "warnings_p" "failure_p") collect (gethash k r)))
       (assert-true (not (fboundp (find-symbol "ANSWER" pkg))))
       (let ((r (checked-op (lambda () (al::load-file-op path)))))
         (assert-equal :true (gethash "loaded" r)) (assert-true (search "actually loaded" (gethash "stdout" r))))
       (assert-equal 41 (funcall (find-symbol "ANSWER" pkg)))
       (fixture-source file pkg "(defun warn-please () (fixture-undefined-function))"
                       "(eval-when (:compile-toplevel) (signal 'sb-ext:compiler-note))")
       (let ((r (with-compilation-unit () (checked-op (lambda () (al::compile-file-op path))))))
         (assert-equal :true (gethash "warnings_p" r))
         (assert-true (has-diagnostic r "style-warning" path)) (assert-true (not (has-diagnostic r "note"))))
       (assert-true (has-diagnostic (checked-op (lambda () (al::compile-file-op path :include-notes t))) "note" path))))))

(deftest compile-failures-preserve-the-live-image
  (call-with-compiler-fixture
   (lambda (src pkg)
     (let* ((file (merge-pathnames "broken.lisp" src))
            (path (fixture-source file pkg "(defun working () :old)")))
       (checked-op (lambda () (al::load-file-op path)))
       (fixture-source file pkg "(defun working () :new)" "(defun broken () (let ((t 1)) t))")
       (dolist (op (list #'al::compile-file-op #'al::load-file-op))
         (let ((r (checked-op (lambda () (funcall op path)) :error-code "COMPILE_ERROR")))
           (assert-equal :true (gethash "failure_p" r)) (assert-equal :false (gethash "loaded" r))
           (assert-true (has-diagnostic r "error" path))
           (assert-equal :old (funcall (find-symbol "WORKING" pkg)))))
       ;; SBCL can emit a FASL with an unusable function body. Only FORCE may
       ;; load it; a fatal reader error leaves no FASL for even FORCE to load.
       (let ((r (checked-op (lambda () (al::load-file-op path :force t)))))
         (assert-equal :true (gethash "failure_p" r)) (assert-equal :true (gethash "loaded" r))
         (assert-equal :new (funcall (find-symbol "WORKING" pkg))))
       (fixture-source file pkg "(defun unfinished (")
       (let ((r (checked-op (lambda () (al::load-file-op path :force t)) :error-code "COMPILE_ERROR")))
         (assert-equal :false (gethash "compiled" r)) (assert-true (has-diagnostic r "error" path)))
       (fixture-source file pkg "(error \"load-time failure\")")
       (let ((r (checked-op (lambda () (al::load-file-op path)) :error-code "COMPILE_ERROR")))
         (assert-equal :true (gethash "compiled" r)) (assert-equal :false (gethash "loaded" r))
         (assert-true (has-diagnostic r "error" path)))
       (checked-op (lambda () (al::load-file-op (namestring (merge-pathnames "absent.lisp" src)))) :error-code "COMPILE_ERROR")
       (checked-op (lambda () (al::load-file-op "relative.lisp")) :error-code "INVALID_PARAMS")))))

(deftest compile-temporary-files-and-timeout
  (call-with-compiler-fixture
   (lambda (src pkg)
     (al::call-with-temp-fasl
      (lambda (a)
        (let ((st (sb-posix:stat (uiop:pathname-directory-pathname a))))
          (assert-equal #o700 (logand #o777 (sb-posix:stat-mode st)))
          (assert-equal (sb-posix:geteuid) (sb-posix:stat-uid st)))
        (al::call-with-temp-fasl (lambda (b) (assert-true (not (equal a b)))))))
     (let* ((path (fixture-source (merge-pathnames "slow.lisp" src) pkg
                                  "(eval-when (:compile-toplevel) (write-string \"entered\") (finish-output) (sleep 3))"))
            (r (checked-op (lambda () (al::load-file-op path)) :error-code "TIMEOUT" :timeout-ms 150)))
       (assert-equal :false (gethash "loaded" r)) (assert-true (search "entered" (gethash "stdout" r)))))))

(deftest compile-asdf-and-host-callbacks
  (call-with-compiler-fixture
   (lambda (src pkg)
     (let* ((name (string-downcase (package-name pkg))) (asd (make-pathname :name name :type "asd" :defaults src)))
       (unwind-protect
            (progn
              (with-open-file (s asd :direction :output :if-exists :error :if-does-not-exist :create)
                (format s "(asdf:defsystem ~S~%  :perform (asdf:load-op (op c) (write-line \"reloaded\"))~%  :perform (asdf:test-op (op c) (write-line \"tested\")))~%" name))
              (asdf:load-asd asd)
              (let ((r (checked-op (lambda () (al::reload-system-op :system name :force t)))))
                (assert-equal name (gethash "system" r)) (assert-true (search "reloaded" (gethash "stdout" r))))
              (let ((r (checked-op (lambda () (al::test-op :system name)))))
                (assert-equal :true (gethash "passed" r)) (assert-true (search "tested" (gethash "stdout" r)))))
         (asdf:clear-system name)))))
  (let ((calls 0))
    (checked-op (lambda () (al::reload-system-op :system "" :reload-fn (lambda () (incf calls)))))
    (assert-equal 1 calls))
  (let ((r (checked-op (lambda () (al::test-op :test-fn (lambda () (values nil 42)))))))
    (assert-equal :true (gethash "passed" r)) (assert-equal '("NIL" "42") (coerce (gethash "values" r) 'list)))
  (let ((r (checked-op (lambda () (al::test-op :test-fn (lambda () (write-string "partial") (error "failed"))))
                       :error-code "EVAL_ERROR")))
    (assert-equal :false (gethash "passed" r)) (assert-equal "partial" (gethash "stdout" r))
    (assert-true (has-diagnostic r "error")))
  (dolist (fn (list #'al::reload-system-op #'al::test-op))
    (checked-op fn :error-code "INVALID_PARAMS")
    (checked-op (lambda () (funcall fn :system "agentlisp-no-such-fixture-system")) :error-code "UNKNOWN_SYSTEM")))
