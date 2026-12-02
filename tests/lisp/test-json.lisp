(in-package #:agentlisp-test)

(deftest json-wire-types
  (let* ((data "[{},{\"k\":[]},\"\",null,false,true]") (value (al::json-decode data)))
    (assert-true (and (vectorp value) (not (stringp value))))
    (assert-equal 'equal (hash-table-test (aref value 0)))
    (assert-equal 0 (hash-table-count (aref value 0)))
    (let ((empty (gethash (copy-seq "k") (aref value 1))))
      (assert-true (and (vectorp empty) (not (stringp empty)) (zerop (length empty)))))
    (assert-equal "" (aref value 2))
    (assert-equal '(:null :false :true) (coerce (subseq value 3) 'list))
    (assert-equal data (al::json-encode value)))
  (assert-equal "[{\"a\":true,\"z\":false},[],null,true]"
                (al::json-encode (al::json-array (al::json-object "z" (al::json-bool nil)
                                                                 "a" (al::json-bool 7))
                                                (al::json-array) :null t)))
  (assert-equal 2 (gethash "duplicate" (al::json-decode "{\"duplicate\":1,\"duplicate\":2}")))
  (assert-signals al:agentlisp-json-error (al::json-object "unpaired"))
  (assert-signals al:agentlisp-json-error (al::json-object :not-a-string 1))
  (dolist (v '(nil :not-a-literal (1 2) 1/2))
    (assert-signals al:agentlisp-json-error (al::json-encode v))))

(deftest json-string-escapes
  (let ((codes (coerce (loop for i below 32 collect (code-char i)) 'string)))
    (dolist (text (list codes "a\\b\"c/d" "λ 水 🚀" (string (code-char #x10ffff))))
      (let ((wire (al::json-encode text)))
        (assert-true (notany (lambda (c) (< (char-code c) 32)) wire))
        (assert-equal text (al::json-decode wire))))
    (assert-equal codes (al::json-decode (with-output-to-string (out)
                                          (write-char #\" out)
                                          (dotimes (i 32) (format out "\\u~4,'0x" i))
                                          (write-char #\" out)))))
  (assert-equal (coerce '(#\" #\\ #\/ #\Backspace #\Page #\Newline #\Return #\Tab) 'string)
                (al::json-decode "\"\\\"\\\\\\/\\b\\f\\n\\r\\t\""))
  (assert-equal "🚀" (al::json-decode "\"\\uD83D\\ude80\""))
  (assert-equal (string (code-char #x10000)) (al::json-decode "\"\\uD800\\uDC00\""))
  (assert-equal (string (code-char #x10ffff)) (al::json-decode "\"\\uDBFF\\uDFFF\""))
  (assert-equal "\"a\\nb\\rc\""
                (with-output-to-string (out)
                  (al::json-encode-to-stream (format nil "a~%b~Cc" #\Return) out))))

(deftest json-malformed-documents
  (dolist (s '("" " " "[" "{" "\"" "\"x" "\"x\\" "\"\\z\"" "\"\\u00\"" "\"\\u00fg\""
               "\"\\uD800\"" "\"\\uDC00\"" "\"\\uD800x\"" "\"\\uD800\\u0000\"" "\"\\uD800\\uD800\""
               "\"\\uD800\\xDC00\"" "[1,]" "[,1]" "[1,,2]" "[1 2]" "{\"a\" 1}" "{a:1}"
               "{\"a\":}" "{\"a\":1,}" "{\"a\":1 \"b\":2}" "{} 123" "{}{}" "[true]x" "truefalse"
               "True" "NULL" "nul" "#.(print 1)" "//x" "٠" "1.٠" "\"\\u٠٠٠١\""))
    (assert-signals al:agentlisp-json-error (al::json-decode s)))
  (dotimes (i 32)
    (assert-signals al:agentlisp-json-error (al::json-decode (format nil "\"~C\"" (code-char i)))))
  (dolist (i '(#xd800 #xdfff))
    (let ((s (string (code-char i))))
      (assert-signals al:agentlisp-json-error (al::json-decode (format nil "\"~A\"" s)))
      (assert-signals al:agentlisp-json-error (al::json-encode s))))
  (assert-signals al:agentlisp-json-error (al::json-decode (format nil "true~C" #\Page)))
  (assert-equal :true (al::json-decode (format nil "~C true~C~%" #\Tab #\Return))))

(deftest json-numbers
  (dolist (s '("01" "-01" "1." "-.5" ".5" "+1" "-" "--1" "1e" "1e+" "1e-" "1e1.2"
               "NaN" "Infinity" "-Infinity" "1/2" "1d0" "0x10" "1_2"))
    (assert-signals al:agentlisp-json-error (al::json-decode s)))
  (assert-equal 0 (al::json-decode "-0"))
  (assert-equal (1- (expt 10 100)) (al::json-decode (make-string 100 :initial-element #\9)))
  (assert-equal -1.25d0 (al::json-decode "-12.5E-1"))
  (assert-equal 1300d0 (al::json-decode "1.3e+003"))
  (assert-equal 9007199254740992d0 (al::json-decode "9007199254740993.0"))
  (assert-true (typep (al::json-decode "1e0") 'double-float))
  (assert-true (minusp (float-sign (al::json-decode "-0.00"))))
  (assert-signals al:agentlisp-json-error (al::json-decode "1.8e308"))
  (let ((digits (make-string 10000 :initial-element #\9)))
    (assert-signals al:agentlisp-json-error (al::json-decode digits))
    (assert-signals al:agentlisp-json-error (al::json-decode (concatenate 'string "1e" digits)))
    (assert-equal 0d0 (al::json-decode (concatenate 'string "0e" digits)))
    (assert-equal -0d0 (al::json-decode (concatenate 'string "-1e-" digits))))
  (assert-signals al:agentlisp-json-error (al::json-encode sb-ext:double-float-positive-infinity))
  (assert-signals al:agentlisp-json-error (al::json-encode sb-ext:single-float-negative-infinity))
  (assert-signals al:agentlisp-json-error (al::json-encode (sb-kernel:make-double-float #x7ff80000 0))))

(deftest json-stable-numeric-printing
  (let ((*print-base* 16) (*read-base* 8) (*print-radix* t) (*print-pretty* t)
        (*print-readably* t) (*print-level* 0) (*print-length* 0)
        (*read-default-float-format* 'single-float))
    (assert-equal "[31,1.25,true]" (al::json-encode (vector 31 1.25d0 t)))
    (dolist (v (list most-positive-double-float least-positive-double-float
                     least-positive-normalized-double-float -1d100 1d-127 -0d0))
      (assert-equal v (al::json-decode (al::json-encode v)))))
  (let ((state (sb-ext:seed-random-state 42)))
    (loop repeat 250 for hi = (random #x7ff00000 state) for lo = (random #x100000000 state)
          for v = (sb-kernel:make-double-float hi lo) do
            (assert-equal v (al::json-decode (al::json-encode v))))))

(deftest json-depth-and-frame-limits
  (flet ((nested (n) (concatenate 'string (make-string n :initial-element #\[) "0"
                                  (make-string n :initial-element #\]))))
    (assert-equal (nested 64) (al::json-encode (al::json-decode (nested 64))))
    (assert-signals al:agentlisp-json-error (al::json-decode (nested 65)))
    (assert-signals al:agentlisp-json-error (al::json-decode "{\"k\":[]}" :max-depth 1))
    (assert-equal :false (al::json-decode "false" :max-depth 0)))
  (let ((circular (vector nil)))
    (setf (aref circular 0) circular)
    (assert-signals al:agentlisp-json-error (al::json-encode circular)))
  (let ((text (make-string 4194304 :initial-element #\Space)))
    (setf (char text 0) #\1)
    (assert-equal 1 (al::json-decode text))
    (assert-signals al:agentlisp-json-error (al::json-decode (concatenate 'string text " "))))
  ;; Fewer than 4 Mi characters, but the quoted text exceeds 4 MiB in UTF-8.
  (let ((text (make-string (+ 2 1048576) :initial-element #\🚀)))
    (setf (char text 0) #\" (char text (1- (length text))) #\")
    (assert-signals al:agentlisp-json-error (al::json-decode text))))
